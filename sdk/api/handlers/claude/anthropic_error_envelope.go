package claude

import (
	"errors"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
)

// anthropicErrorEnvelope returns the upstream error text when it is a valid
// Anthropic error envelope: top-level "type":"error" and an "error" object with
// string "type" and "message". A proxy refusal built in that shape is
// written unchanged too.
func anthropicErrorEnvelope(msg *interfaces.ErrorMessage) ([]byte, bool) {
	if msg == nil || msg.Error == nil {
		return nil, false
	}
	// A local model cooldown is not an upstream envelope; it keeps the cooldown
	// message with its reset time, as the stream path does.
	var cooldown interface{ IsModelCooldown() bool }
	if errors.As(msg.Error, &cooldown) && cooldown != nil && cooldown.IsModelCooldown() {
		return nil, false
	}
	text := strings.TrimSpace(msg.Error.Error())
	if !ojson.Valid(text) {
		return nil, false
	}
	root := ojson.Parse(text)
	if root.Get("type").String() != "error" || !root.Get("error").IsObject() {
		return nil, false
	}
	if root.Get("error.type").Type != ojson.String || root.Get("error.message").Type != ojson.String {
		return nil, false
	}
	return []byte(text), true
}
