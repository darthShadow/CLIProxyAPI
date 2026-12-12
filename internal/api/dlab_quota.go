package api

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"golang.org/x/sync/singleflight"
)

// Fork: GET /dlab-quota lets T3, CodexBar, and the upkeep job read the DLab credit balance
// through the codex proxy, so only this proxy's config holds the DLab key. It sends one
// usage GET at most once per dlabCacheTTL, after a good read or a failed call alike, and never a
// model request (AGENTS.md, Fork rules). The route keeps the last good answer: it serves it within
// the TTL, and when a DLab call fails (a 429 included) it serves it unchanged, so checkedAt keeps
// the original read time. The key sits in
// the upstream URL path, and a *url.Error prints that URL. So the handler never formats,
// wraps, logs, or returns an upstream error value; each failure maps to a fixed answer.

// dlabUsageOrigin is the DLab usage API origin, and dlabNow the route's clock; only tests assign them.
var (
	dlabUsageOrigin = "https://api.dlabkeys.com"
	dlabNow         = time.Now
)

const (
	dlabHost         = "api.dlabkeys.com"
	dlabMaxBodyBytes = 1 << 20
	dlabTimeLayout   = "2006-01-02T15:04:05Z"
	dlabCacheTTL     = 5 * time.Minute
)

// dlabLast holds the last good answer with the DLab key it was read with (a config reload can
// change the key) and its read time, and the last failed call with its key, time, and fixed text.
// dlabCalls shares one in-flight DLab call per key.
var (
	dlabLast struct {
		sync.Mutex
		key      string
		answer   dlabQuotaAnswer
		readAt   time.Time
		failKey  string
		failedAt time.Time
		failText string
	}
	dlabCalls singleflight.Group
)

// dlabResult is one DLab call's outcome: an answer, or the fixed text of its failure.
type dlabResult struct {
	answer   dlabQuotaAnswer
	failText string
}

// dlabWithinTTL answers without a DLab call when key's last good read, or else its last failed
// call, is under dlabCacheTTL old.
func dlabWithinTTL(key string) (dlabResult, bool) {
	dlabLast.Lock()
	defer dlabLast.Unlock()
	now := dlabNow()
	if dlabLast.key == key && now.Sub(dlabLast.readAt) < dlabCacheTTL {
		return dlabResult{answer: dlabLast.answer}, true
	}
	if dlabLast.failText != "" && dlabLast.failKey == key && now.Sub(dlabLast.failedAt) < dlabCacheTTL {
		return dlabResult{failText: dlabLast.failText}, true
	}
	return dlabResult{}, false
}

// dlabLastGood returns the last good answer read with key, however old.
func dlabLastGood(key string) (dlabQuotaAnswer, bool) {
	dlabLast.Lock()
	defer dlabLast.Unlock()
	return dlabLast.answer, dlabLast.key == key
}

// dlabFailed returns a failed call as the call's outcome and records it for key, which starts the
// wait. A call that failed in I/O while the requester's context ended says nothing about DLab, so it
// records nothing; a refusal DLab answered (a status, size, or parse failure) is recorded either way.
func dlabFailed(ctx context.Context, key, text string, ioFailed bool) dlabResult {
	if !ioFailed || ctx.Err() == nil {
		dlabLast.Lock()
		dlabLast.failKey, dlabLast.failedAt, dlabLast.failText = key, dlabNow(), text
		dlabLast.Unlock()
	}
	return dlabResult{failText: text}
}

type dlabWindow struct {
	ID          string  `json:"id"`
	Kind        string  `json:"kind"`
	Label       string  `json:"label"`
	UsedPercent float64 `json:"usedPercent"`
	ResetsAt    string  `json:"resetsAt"`
}

type dlabAccount struct {
	ID      string       `json:"id"`
	Label   string       `json:"label"`
	Windows []dlabWindow `json:"windows"`
}

type dlabBalance struct {
	PlanID            *string  `json:"planId"`
	PlanName          string   `json:"planName"`
	Cadence           string   `json:"cadence"`
	AllowanceUsed     float64  `json:"allowanceUsed"`
	AllowanceCredits  float64  `json:"allowanceCredits"`
	AllowanceLeft     float64  `json:"allowanceLeft"`
	AllowanceResetsAt string   `json:"allowanceResetsAt"`
	BonusLeft         *float64 `json:"bonusLeft"`
	PlanEndsAt        *string  `json:"planEndsAt"`
	CheckedAt         string   `json:"checkedAt"`
}

type dlabQuotaAnswer struct {
	Version  int           `json:"version"`
	Accounts []dlabAccount `json:"accounts"`
	DLab     dlabBalance   `json:"dlab"`
}

func dlabFail(c *gin.Context, status int, text string) {
	c.JSON(status, gin.H{"error": text})
}

// dlabKey returns the first codex-api-key entry that points at DLab and holds a key.
func dlabKey(entries []config.CodexKey) string {
	for _, entry := range entries {
		parsed, errParse := url.Parse(entry.BaseURL)
		if errParse != nil || parsed.Hostname() != dlabHost {
			continue
		}
		if key := strings.TrimSpace(entry.APIKey); key != "" {
			return key
		}
	}
	return ""
}

func (s *Server) dlabQuota(c *gin.Context) {
	cfg := s.getConfig()
	key := dlabKey(cfg.CodexKey)
	if key == "" {
		dlabFail(c, http.StatusServiceUnavailable, "dlab usage: no DLab key in this proxy's config")
		return
	}
	result, done := dlabWithinTTL(key)
	if !done {
		// A burst after expiry shares one DLab call. The call re-checks first, so a request that
		// missed just before another call finished does not start a second.
		shared, _, _ := dlabCalls.Do(key, func() (any, error) {
			if result, done := dlabWithinTTL(key); done {
				return result, nil
			}
			return dlabFetch(c.Request.Context(), cfg, key), nil
		})
		result = shared.(dlabResult)
	}
	if result.failText == "" {
		c.JSON(http.StatusOK, result.answer)
		return
	}
	if answer, found := dlabLastGood(key); found {
		c.JSON(http.StatusOK, answer)
		return
	}
	dlabFail(c, http.StatusBadGateway, result.failText)
}

// dlabFetch makes one DLab usage call and records its outcome. It runs under the first
// requester's context, so that client's disconnect ends the call for everyone waiting on it.
func dlabFetch(ctx context.Context, cfg *config.Config, key string) dlabResult {
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet,
		dlabUsageOrigin+"/usage/"+url.PathEscape(key)+"?limit=1&offset=0", nil)
	if errReq != nil {
		return dlabFailed(ctx, key, "dlab usage: unreachable", false)
	}
	req.Header.Set("Accept", "application/json")

	client := util.SetProxy(&cfg.SDKConfig, &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})
	resp, errDo := client.Do(req)
	if errDo != nil {
		return dlabFailed(ctx, key, "dlab usage: unreachable", true)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return dlabFailed(ctx, key, "dlab usage: http "+strconv.Itoa(resp.StatusCode), false)
	}
	// Read one byte past the cap: a body over the cap is refused, not answered from its prefix.
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, dlabMaxBodyBytes+1))
	if errRead != nil || len(body) > dlabMaxBodyBytes {
		return dlabFailed(ctx, key, "dlab usage: unexpected response", errRead != nil)
	}
	now := dlabNow()
	answer, ok := buildDLabAnswer(body, now)
	if !ok {
		return dlabFailed(ctx, key, "dlab usage: unexpected response", false)
	}
	dlabLast.Lock()
	dlabLast.key, dlabLast.answer, dlabLast.readAt = key, answer, now
	dlabLast.failText = ""
	dlabLast.Unlock()
	return dlabResult{answer: answer}
}

// buildDLabAnswer validates DLab's usage body and builds the route's answer from the named fields only.
func buildDLabAnswer(body []byte, now time.Time) (dlabQuotaAnswer, bool) {
	var root map[string]any
	if errParse := json.Unmarshal(body, &root); errParse != nil {
		return dlabQuotaAnswer{}, false
	}
	credits, _ := root["credits"].(map[string]any)
	allowance, _ := credits["allowance"].(map[string]any)
	planName, _ := credits["planName"].(string)
	cadence, okCadence := allowance["cadence"].(string)
	used, okUsed := allowance["used"].(float64)
	period, okPeriod := allowance["periodCredits"].(float64)
	resetsAt, okReset := dlabTime(allowance["nextResetAt"])
	if planName == "" || !okCadence || !okUsed || !okPeriod || period <= 0 || !okReset {
		return dlabQuotaAnswer{}, false
	}

	kind, label := "other", "Credits"
	switch cadence {
	case "weekly":
		kind, label = "weekly", "Weekly credits"
	case "daily":
		label = "Daily credits"
	}
	balance := dlabBalance{
		PlanName:          planName,
		Cadence:           cadence,
		AllowanceUsed:     used,
		AllowanceCredits:  period,
		AllowanceLeft:     math.Max(0, period-used),
		AllowanceResetsAt: resetsAt,
		CheckedAt:         now.UTC().Format(dlabTimeLayout),
	}
	if planID, ok := credits["planId"].(string); ok {
		balance.PlanID = &planID
	}
	if bonus, ok := credits["bonusRemaining"].(float64); ok {
		bonus = math.Max(0, bonus)
		balance.BonusLeft = &bonus
	}
	// DLab sends expiresAt under credits and subscriptionExpiresAt at the body root.
	for _, value := range []any{credits["expiresAt"], root["subscriptionExpiresAt"]} {
		if ends, ok := dlabTime(value); ok {
			balance.PlanEndsAt = &ends
			break
		}
	}
	return dlabQuotaAnswer{
		Version: 1,
		Accounts: []dlabAccount{{
			ID:    "dlab",
			Label: "DLab " + planName,
			Windows: []dlabWindow{{
				ID:          "allowance",
				Kind:        kind,
				Label:       label,
				UsedPercent: math.Min(100, math.Max(0, used/period*100)),
				ResetsAt:    resetsAt,
			}},
		}},
		DLab: balance,
	}, true
}

// dlabTime parses an RFC 3339 string and writes it in UTC Z form.
func dlabTime(v any) (string, bool) {
	text, ok := v.(string)
	if !ok {
		return "", false
	}
	parsed, errParse := time.Parse(time.RFC3339, text)
	if errParse != nil {
		return "", false
	}
	return parsed.UTC().Format(dlabTimeLayout), true
}
