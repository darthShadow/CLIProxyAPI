package helps

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const (
	antigravityCompactionCapsulePrefix    = "cpa-ag-compact-v1:"
	antigravityCompactionItemIDPrefix     = "cmp_ag_compact_"
	antigravityCompactionResponseIDPrefix = "resp_ag_compact_"
	fixedCompactionKeySecret              = "CLIProxyAPI"
)

type antigravityCompactionCapsuleData struct {
	Summary   string `json:"summary"`
	Model     string `json:"model"`
	CreatedAt int64  `json:"created_at"`
}

// RecognizedAntigravityCompactionCapsule reports whether encrypted content uses the CPA capsule prefix.
func RecognizedAntigravityCompactionCapsule(encryptedContent string) bool {
	return strings.HasPrefix(strings.TrimSpace(encryptedContent), antigravityCompactionCapsulePrefix)
}

// RecognizedResponsesCompactionResponseID reports whether responseID is a locally synthesized CPA compaction response ID.
func RecognizedResponsesCompactionResponseID(responseID string) bool {
	return strings.HasPrefix(strings.TrimSpace(responseID), antigravityCompactionResponseIDPrefix)
}

func isRecognizedCPACompactionItem(item ojson.Result) bool {
	if item.Get("type").String() != "compaction" {
		return false
	}
	if RecognizedAntigravityCompactionCapsule(item.Get("encrypted_content").String()) {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(item.Get("id").String()), antigravityCompactionItemIDPrefix)
}

// HasRecognizedResponsesCompactionItem checks whether input contains a CPA-minted compaction item.
func HasRecognizedResponsesCompactionItem(payload []byte) bool {
	input := ojson.GetBytesNoCopy(payload, "input")
	if !input.IsArray() {
		return false
	}
	for _, item := range input.Array() {
		if isRecognizedCPACompactionItem(item) {
			return true
		}
	}
	return false
}

// HasResponsesCompactionTrigger checks whether input contains a compaction_trigger item.
func HasResponsesCompactionTrigger(payload []byte) bool {
	input := ojson.GetBytesNoCopy(payload, "input")
	if !input.IsArray() {
		return false
	}
	for _, item := range input.Array() {
		if item.Get("type").String() == "compaction_trigger" {
			return true
		}
	}
	return false
}

// HasResponsesCompactionItem checks whether input contains a compaction item.
func HasResponsesCompactionItem(payload []byte) bool {
	input := ojson.GetBytesNoCopy(payload, "input")
	if !input.IsArray() {
		return false
	}
	for _, item := range input.Array() {
		if item.Get("type").String() == "compaction" {
			return true
		}
	}
	return false
}

// HasResponsesCompactionTriggerRequest reports whether req.Payload or opts.OriginalRequest contains a compaction_trigger item.
func HasResponsesCompactionTriggerRequest(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	return HasResponsesCompactionTrigger(req.Payload) || HasResponsesCompactionTrigger(opts.OriginalRequest)
}

// DropForeignResponsesCompactionItems removes compaction items whose encrypted_content does not use the CPA capsule prefix.
func DropForeignResponsesCompactionItems(payload []byte, provider string) []byte {
	if len(payload) == 0 {
		return payload
	}
	doc := ojson.NewDoc(payload)
	if !DropForeignResponsesCompactionItemsDoc(doc, provider) {
		return payload
	}
	return doc.Bytes()
}

// DropForeignResponsesCompactionItemsDoc removes non-CPA compaction items in place on doc.
func DropForeignResponsesCompactionItemsDoc(doc *ojson.Doc, provider string) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	input := doc.Get("input")
	if !input.IsArray() {
		return false
	}
	dropped := 0
	items := make([]string, 0, len(input.Array()))
	for _, item := range input.Array() {
		if item.Get("type").String() == "compaction" && !isRecognizedCPACompactionItem(item) {
			dropped++
			continue
		}
		items = append(items, item.Raw)
	}
	if dropped == 0 {
		return false
	}
	log.Warnf("%s compaction: dropped %d non-CPA compaction item(s)", provider, dropped)
	return doc.SetRaw("input", "["+strings.Join(items, ",")+"]") == nil
}

// ExpandResponsesCompactionCapsules drops foreign compaction items and expands recognized CPA compaction capsules in req and opts.
func ExpandResponsesCompactionCapsules(req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options, provider string) error {
	sameOriginal := req != nil && opts != nil && len(opts.OriginalRequest) > 0 && bytes.Equal(req.Payload, opts.OriginalRequest)
	if req != nil && len(req.Payload) > 0 {
		doc := ojson.NewDoc(req.Payload)
		changed := DropForeignResponsesCompactionItemsDoc(doc, provider)
		expanded, errExpand := ExpandAntigravityCompactionCapsulesDoc(doc)
		if errExpand != nil {
			return errExpand
		}
		if changed || expanded {
			req.Payload = doc.Bytes()
		}
	}
	if opts != nil && len(opts.OriginalRequest) > 0 {
		if sameOriginal {
			opts.OriginalRequest = req.Payload
			return nil
		}
		doc := ojson.NewDoc(opts.OriginalRequest)
		changed := DropForeignResponsesCompactionItemsDoc(doc, provider)
		expanded, errExpand := ExpandAntigravityCompactionCapsulesDoc(doc)
		if errExpand != nil {
			return errExpand
		}
		if changed || expanded {
			opts.OriginalRequest = doc.Bytes()
		}
	}
	return nil
}

// ExpandRecognizedResponsesCompactionCapsules expands recognized CPA compaction capsules in req and opts while preserving foreign compaction items.
func ExpandRecognizedResponsesCompactionCapsules(req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options) error {
	sameOriginal := req != nil && opts != nil && len(opts.OriginalRequest) > 0 && bytes.Equal(req.Payload, opts.OriginalRequest)
	if req != nil && HasRecognizedResponsesCompactionItem(req.Payload) {
		expanded, errExpand := ExpandRecognizedAntigravityCompactionCapsules(req.Payload)
		if errExpand != nil {
			return errExpand
		}
		req.Payload = expanded
	}
	if opts != nil && len(opts.OriginalRequest) > 0 {
		if sameOriginal {
			opts.OriginalRequest = req.Payload
			return nil
		}
		if HasRecognizedResponsesCompactionItem(opts.OriginalRequest) {
			expanded, errExpand := ExpandRecognizedAntigravityCompactionCapsules(opts.OriginalRequest)
			if errExpand != nil {
				return errExpand
			}
			opts.OriginalRequest = expanded
		}
	}
	return nil
}

// deriveAntigravityCompactionKey derives an AES-256 key from the fixed CLIProxyAPI secret.
func deriveAntigravityCompactionKey() []byte {
	h := sha256.Sum256([]byte(fixedCompactionKeySecret))
	return h[:]
}

// SealAntigravityCompaction encrypts summary data into an opaque capsule using AES-GCM.
func SealAntigravityCompaction(summary, modelName string) (string, error) {
	data := antigravityCompactionCapsuleData{
		Summary:   summary,
		Model:     modelName,
		CreatedAt: time.Now().Unix(),
	}
	plaintext, errMarshal := json.Marshal(data)
	if errMarshal != nil {
		return "", fmt.Errorf("marshal compaction capsule: %w", errMarshal)
	}

	key := deriveAntigravityCompactionKey()
	block, errCipher := aes.NewCipher(key)
	if errCipher != nil {
		return "", fmt.Errorf("create cipher: %w", errCipher)
	}

	gcm, errGCM := cipher.NewGCM(block)
	if errGCM != nil {
		return "", fmt.Errorf("create gcm: %w", errGCM)
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, errRead := io.ReadFull(rand.Reader, nonce); errRead != nil {
		return "", fmt.Errorf("generate nonce: %w", errRead)
	}

	ciphertext := gcm.Seal(nonce, nonce, plaintext, nil)
	return antigravityCompactionCapsulePrefix + base64.RawURLEncoding.EncodeToString(ciphertext), nil
}

// UnsealAntigravityCompaction decrypts and validates an opaque capsule.
func UnsealAntigravityCompaction(encryptedContent string) (string, error) {
	encryptedContent = strings.TrimSpace(encryptedContent)
	if !strings.HasPrefix(encryptedContent, antigravityCompactionCapsulePrefix) {
		return "", fmt.Errorf("unrecognized compaction capsule format")
	}

	raw := strings.TrimPrefix(encryptedContent, antigravityCompactionCapsulePrefix)
	ciphertext, errDecode := base64.RawURLEncoding.DecodeString(raw)
	if errDecode != nil {
		return "", fmt.Errorf("decode compaction capsule: %w", errDecode)
	}

	key := deriveAntigravityCompactionKey()
	block, errCipher := aes.NewCipher(key)
	if errCipher != nil {
		return "", fmt.Errorf("create cipher: %w", errCipher)
	}

	gcm, errGCM := cipher.NewGCM(block)
	if errGCM != nil {
		return "", fmt.Errorf("create gcm: %w", errGCM)
	}

	nonceSize := gcm.NonceSize()
	if len(ciphertext) < nonceSize+gcm.Overhead() {
		return "", fmt.Errorf("compaction capsule ciphertext too short")
	}

	nonce, encrypted := ciphertext[:nonceSize], ciphertext[nonceSize:]
	plaintext, errOpen := gcm.Open(nil, nonce, encrypted, nil)
	if errOpen != nil {
		return "", fmt.Errorf("invalid or corrupted compaction capsule: %w", errOpen)
	}

	var data antigravityCompactionCapsuleData
	if errUnmarshal := json.Unmarshal(plaintext, &data); errUnmarshal != nil {
		return "", fmt.Errorf("unmarshal compaction capsule: %w", errUnmarshal)
	}
	return data.Summary, nil
}

// ExpandAntigravityCompactionCapsules expands compaction items in input into developer context.
func ExpandAntigravityCompactionCapsules(payload []byte) ([]byte, error) {
	if len(payload) == 0 {
		return payload, nil
	}
	doc := ojson.NewDoc(payload)
	changed, errExpand := ExpandAntigravityCompactionCapsulesDoc(doc)
	if errExpand != nil {
		return nil, errExpand
	}
	if !changed {
		return payload, nil
	}
	return doc.Bytes(), nil
}

// ExpandAntigravityCompactionCapsulesDoc expands compaction items in input into developer context in place on doc.
func ExpandAntigravityCompactionCapsulesDoc(doc *ojson.Doc) (bool, error) {
	if doc == nil || doc.Len() == 0 {
		return false, nil
	}
	input := doc.Get("input")
	if !input.IsArray() {
		return false, nil
	}

	type capsuleExpansion struct {
		index   int
		summary string
	}
	var expansions []capsuleExpansion
	for idx, item := range input.Array() {
		if item.Get("type").String() == "compaction" {
			encryptedContent := item.Get("encrypted_content").String()
			summary, errUnseal := UnsealAntigravityCompaction(encryptedContent)
			if errUnseal != nil {
				return false, fmt.Errorf("invalid compaction capsule: %w", errUnseal)
			}
			expansions = append(expansions, capsuleExpansion{index: idx, summary: summary})
		}
	}
	if len(expansions) == 0 {
		return false, nil
	}
	for _, exp := range expansions {
		itemPath := fmt.Sprintf("input.%d", exp.index)
		if errSet := doc.SetRaw(itemPath, `{"type":"message","role":"developer","content":[{"type":"input_text"}]}`); errSet != nil {
			return false, errSet
		}
		if errSet := doc.Set(itemPath+".content.0.text", "Context summary from previous turns:\n"+exp.summary); errSet != nil {
			return false, errSet
		}
	}
	return true, nil
}

// ExpandRecognizedAntigravityCompactionCapsules expands recognized CPA compaction items in input into developer context while leaving non-CPA compaction items untouched.
func ExpandRecognizedAntigravityCompactionCapsules(payload []byte) ([]byte, error) {
	if len(payload) == 0 {
		return payload, nil
	}
	doc := ojson.NewDoc(payload)
	changed, errExpand := ExpandRecognizedAntigravityCompactionCapsulesDoc(doc)
	if errExpand != nil {
		return nil, errExpand
	}
	if !changed {
		return payload, nil
	}
	return doc.Bytes(), nil
}

// ExpandRecognizedAntigravityCompactionCapsulesDoc expands recognized CPA compaction items in input in place on doc.
func ExpandRecognizedAntigravityCompactionCapsulesDoc(doc *ojson.Doc) (bool, error) {
	if doc == nil || doc.Len() == 0 {
		return false, nil
	}
	input := doc.Get("input")
	if !input.IsArray() {
		return false, nil
	}

	type capsuleExpansion struct {
		index   int
		summary string
	}
	var expansions []capsuleExpansion
	for idx, item := range input.Array() {
		if isRecognizedCPACompactionItem(item) {
			encryptedContent := item.Get("encrypted_content").String()
			summary, errUnseal := UnsealAntigravityCompaction(encryptedContent)
			if errUnseal != nil {
				return false, fmt.Errorf("invalid compaction capsule: %w", errUnseal)
			}
			expansions = append(expansions, capsuleExpansion{index: idx, summary: summary})
		}
	}
	if len(expansions) == 0 {
		return false, nil
	}
	for _, exp := range expansions {
		itemPath := fmt.Sprintf("input.%d", exp.index)
		if errSet := doc.SetRaw(itemPath, `{"type":"message","role":"developer","content":[{"type":"input_text"}]}`); errSet != nil {
			return false, errSet
		}
		if errSet := doc.Set(itemPath+".content.0.text", "Context summary from previous turns:\n"+exp.summary); errSet != nil {
			return false, errSet
		}
	}
	return true, nil
}
