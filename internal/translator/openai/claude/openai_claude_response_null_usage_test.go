package claude

import (
	"fmt"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestOpenAIStreamNullCachedTokensKeepsEarlierCount(t *testing.T) {
	for _, tc := range []struct {
		leaf string
		want int64
	}{{"null", 40}, {"0", 0}} {
		t.Run(tc.leaf, func(t *testing.T) {
			events := runStream(t, `{"model":"gpt-6.1-sol","stream":true,"messages":[]}`,
				`{"id":"c1","model":"gpt-6.1-sol","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":100,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":40}}}`,
				fmt.Sprintf(`{"id":"c1","model":"gpt-6.1-sol","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":%s}}}`, tc.leaf))
			count := 0
			for _, event := range events {
				if event.Type == "message_delta" {
					count++
					got := ojson.Parse(event.Payload)
					if cached, output := got.Get("usage.cache_read_input_tokens").Int(), got.Get("usage.output_tokens").Int(); cached != tc.want || output != 7 {
						t.Fatalf("usage = %s, want cached %d and output 7", got.Get("usage").Raw, tc.want)
					}
				}
			}
			if count != 1 {
				t.Fatalf("message_delta count = %d, want 1", count)
			}
		})
	}
}
