package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// The as-sent path serves a Claude-format request that is not confirmed native
// Claude Code when claude-code.forward-unconfirmed-as-sent is true. The request
// goes upstream with the client's body bytes, the client's headers, and the
// login's credential, and nothing else: no translation, identity, billing block,
// cch, signer, payload rule, or added beta. The response goes back as received.

// sendClaudeAsSent builds and sends one as-sent request to baseURL+path. The
// caller owns the response body. fast reports a Fast-mode request on Anthropic's
// own origin, which keeps the direct-error handling of the native path.
func (e *ClaudeExecutor) sendClaudeAsSent(ctx context.Context, auth *cliproxyauth.Auth, reporter *helps.UsageReporter, path string, incoming http.Header, body []byte) (httpReq *http.Request, httpResp *http.Response, fast bool, err error) {
	apiKey, baseURL := claudeCreds(auth)
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	url := baseURL + path
	// A body the handler decoded goes upstream as the client's compressed bytes
	// with its Content-Encoding; body stays the decoded form for the checks below.
	wireBody, wireEncoding, encoded := cliproxyexecutor.EncodedRequestBody(ctx, body)
	if !encoded {
		wireBody = body
	}
	// httpReq, err = http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	httpReq, err = http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(wireBody))
	if err != nil {
		return nil, nil, false, err
	}
	httpReq.Header = helps.ClaudeAsSentHeaders(incoming)
	if encoded {
		httpReq.Header.Set("Content-Encoding", wireEncoding)
	}
	setClaudeAsSentCredential(httpReq, auth, apiKey)
	fast = isAnthropicUpstreamBase(baseURL) && claudeRequestIsFast(httpReq, body)
	authID, authLabel, authType, authValue := claudeAuthLogIdentity(auth)
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      body,
		Provider:  e.upstreamRequestLogProvider(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})
	httpClient := helps.NewClaudeAsSentHTTPClient(ctx, e.cfg, auth)
	if reporter != nil {
		httpClient = reporter.TrackHTTPClient(httpClient)
	}
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	httpResp, err = httpClient.Do(httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, nil, fast, wrapClaudeFastRequestError(fast, 0, err)
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	return httpReq, httpResp, fast, nil
}

// setClaudeAsSentCredential sets the one upstream credential, by the form rule
// of the native path: an API key goes in x-api-key on Anthropic's origin and
// every other credential in a bearer header.
func setClaudeAsSentCredential(r *http.Request, auth *cliproxyauth.Auth, apiKey string) {
	r.Header.Del("Authorization")
	r.Header.Del("x-api-key")
	if apiKey == "" {
		return
	}
	if isAnthropicUpstreamURL(r.URL) && !claudeCredentialUsesOAuth(auth, apiKey) {
		r.Header.Set("x-api-key", apiKey)
		return
	}
	r.Header.Set("Authorization", "Bearer "+apiKey)
}

// claudeAsSentStatusError reads a non-2xx upstream response and returns its
// error. A 401 goes back to the client as sent, as 402 and 403 do: it is
// request-scoped, so the shared handling neither condemns the login's token nor
// schedules a refresh nor cools the model. Other statuses keep the shared
// classification.
func (e *ClaudeExecutor) claudeAsSentStatusError(ctx context.Context, httpResp *http.Response, fast bool) error {
	errBody, decErr := decodeResponseBody(httpResp.Body, claudeResponseContentEncoding(httpResp.Header))
	if decErr != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, decErr)
		msg := fmt.Sprintf("failed to decode error response body: %v", decErr)
		helps.LogWithRequestID(ctx).Warn(msg)
		return wrapClaudeFastRequestError(fast, httpResp.StatusCode, classifyClaudeUpstreamErrorWithCooling(httpResp.StatusCode, httpResp.Header, []byte(msg), e.modelLevelCooling()))
	}
	b, readErr := io.ReadAll(errBody)
	helps.AppendAPIResponseChunk(ctx, e.cfg, b)
	if readErr != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, readErr)
		msg := fmt.Sprintf("failed to read error response body: %v", readErr)
		helps.LogWithRequestID(ctx).Warn(msg)
		if len(b) == 0 {
			b = []byte(msg)
		}
	}
	helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
	if errClose := errBody.Close(); errClose != nil {
		log.Errorf("response body close error: %v", errClose)
	}
	if fast || billingPassthroughStatus(httpResp.StatusCode) || httpResp.StatusCode == http.StatusUnauthorized {
		return newClaudeFastDirectResponseError(httpResp, b)
	}
	return classifyClaudeUpstreamErrorWithCooling(httpResp.StatusCode, httpResp.Header, b, e.modelLevelCooling())
}

// readClaudeAsSentBody decodes and reads a 2xx response body.
func (e *ClaudeExecutor) readClaudeAsSentBody(ctx context.Context, httpResp *http.Response, fast bool) ([]byte, error) {
	decodedBody, err := decodeResponseBody(httpResp.Body, claudeResponseContentEncoding(httpResp.Header))
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		return nil, wrapClaudeFastRequestError(fast, httpResp.StatusCode, err)
	}
	defer func() {
		if errClose := decodedBody.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
	}()
	data, err := io.ReadAll(decodedBody)
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, wrapClaudeFastRequestError(fast, httpResp.StatusCode, err)
	}
	return data, nil
}

// executeClaudeAsSent is the as-sent tail of Execute. body is the client's body.
func (e *ClaudeExecutor) executeClaudeAsSent(ctx context.Context, auth *cliproxyauth.Auth, reporter *helps.UsageReporter, body []byte, incoming http.Header) (cliproxyexecutor.Response, error) {
	_, httpResp, fast, err := e.sendClaudeAsSent(ctx, auth, reporter, "/v1/messages", incoming, body)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return cliproxyexecutor.Response{}, e.claudeAsSentStatusError(ctx, httpResp, fast)
	}
	data, err := e.readClaudeAsSentBody(ctx, httpResp, fast)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	reporter.ObserveResponseModel(data)
	if refusalMsg, blocked := clienterror.ClaudePolicyRefusalMessage(data); blocked {
		errRefusal := wrapClaudeFastRequestError(fast, httpResp.StatusCode, statusErr{code: http.StatusBadRequest, msg: refusalMsg})
		helps.RecordAPIResponseError(ctx, e.cfg, errRefusal)
		reporter.PublishFailureWithDetail(ctx, helps.ParseClaudeUsage(data), errRefusal)
		return cliproxyexecutor.Response{}, errRefusal
	}
	reporter.Publish(ctx, helps.ParseClaudeUsage(data))
	return cliproxyexecutor.Response{Payload: data, Headers: httpResp.Header.Clone()}, nil
}

// countClaudeAsSent is the as-sent tail of CountTokens. body is the client's body.
func (e *ClaudeExecutor) countClaudeAsSent(ctx context.Context, auth *cliproxyauth.Auth, body []byte, incoming http.Header) (cliproxyexecutor.Response, error) {
	_, httpResp, fast, err := e.sendClaudeAsSent(ctx, auth, nil, "/v1/messages/count_tokens", incoming, body)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return cliproxyexecutor.Response{}, e.claudeAsSentStatusError(ctx, httpResp, fast)
	}
	data, err := e.readClaudeAsSentBody(ctx, httpResp, fast)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	return cliproxyexecutor.Response{Payload: data, Headers: httpResp.Header.Clone()}, nil
}

// executeClaudeAsSentStream is the as-sent tail of ExecuteStream. It forwards each
// complete SSE event as received and reports usage and a stream that ends early.
func (e *ClaudeExecutor) executeClaudeAsSentStream(ctx context.Context, auth *cliproxyauth.Auth, reporter *helps.UsageReporter, body []byte, incoming http.Header) (*cliproxyexecutor.StreamResult, error) {
	apiKey, _ := claudeCreds(auth)
	fp := resolveClaudeFingerprintPolicy(e.cfg, auth, apiKey)
	_, httpResp, fast, err := e.sendClaudeAsSent(ctx, auth, reporter, "/v1/messages", incoming, body)
	if err != nil {
		return nil, err
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return nil, e.claudeAsSentStatusError(ctx, httpResp, fast)
	}
	decodedBody, err := decodeResponseBody(httpResp.Body, claudeResponseContentEncoding(httpResp.Header))
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		return nil, wrapClaudeFastRequestError(fast, httpResp.StatusCode, err)
	}
	out := make(chan cliproxyexecutor.StreamChunk, 1)
	go func() {
		defer close(out)
		defer func() {
			if errClose := decodedBody.Close(); errClose != nil {
				log.Errorf("response body close error: %v", errClose)
			}
		}()
		var streamUsage helps.StreamUsageBuffer
		defer streamUsage.Publish(ctx, reporter)
		emitCancellation := func(cause error) bool {
			cancelErr := newClaudeOAuthCancellationError(ctx, fp.OAuthCancellation, cause)
			if cancelErr != nil {
				helps.RecordAPIResponseError(ctx, e.cfg, cancelErr)
				streamUsage.PublishFailure(ctx, reporter, cancelErr)
				select {
				case out <- cliproxyexecutor.StreamChunk{Err: cancelErr}:
				default:
				}
				return true
			}
			c := cause
			if ctx != nil && ctx.Err() != nil {
				c = ctx.Err()
			}
			if errors.Is(c, context.Canceled) {
				helps.RecordAPIResponseError(ctx, e.cfg, c)
				streamUsage.PublishFailure(ctx, reporter, c)
				return true
			}
			return false
		}
		scanner := bufio.NewScanner(decodedBody)
		scanner.Buffer(nil, 52_428_800) // 50MB
		var event bytes.Buffer
		var upstreamMessageID string
		var upstreamStreamErr error
		upstreamCompleted := false
		flushEvent := func() bool {
			if event.Len() == 0 {
				return true
			}
			observeClaudeSSEEvent(event.Bytes(), &upstreamMessageID, &upstreamCompleted, &upstreamStreamErr)
			streamUsage.ObserveClaudeSSEEvent(event.Bytes())
			cloned := bytes.Clone(event.Bytes())
			event.Reset()
			select {
			case out <- cliproxyexecutor.StreamChunk{Payload: cloned}:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for scanner.Scan() {
			line := scanner.Bytes()
			helps.AppendAPIResponseChunk(ctx, e.cfg, line)
			reporter.ObserveResponseModel(line)
			streamUsage.ObserveClaudeStream(line)
			event.Write(line)
			event.WriteByte('\n')
			if len(bytes.TrimSpace(line)) == 0 {
				if !flushEvent() {
					emitCancellation(ctx.Err())
					return
				}
				if upstreamCompleted || (upstreamStreamErr != nil && !clienterror.IsClaudePolicyRefusalError(upstreamStreamErr)) {
					break
				}
			}
		}
		if !flushEvent() {
			emitCancellation(ctx.Err())
			return
		}
		if !upstreamCompleted || upstreamStreamErr != nil {
			if emitCancellation(scanner.Err()) {
				return
			}
			errScan := scanner.Err()
			if errScan == nil {
				errScan = upstreamStreamErr
			}
			if errScan == nil && ctx.Err() == nil {
				errScan = statusErr{code: http.StatusBadGateway, msg: "upstream stream closed before message_stop"}
			}
			if errScan != nil {
				errScan = wrapClaudeFastRequestError(fast, httpResp.StatusCode, errScan)
				helps.RecordAPIResponseError(ctx, e.cfg, errScan)
				streamUsage.PublishFailure(ctx, reporter, errScan)
				select {
				case out <- cliproxyexecutor.StreamChunk{Err: errScan}:
				case <-ctx.Done():
				}
			}
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}, nil
}
