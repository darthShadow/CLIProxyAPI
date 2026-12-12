package executor

import (
	"context"
	"testing"
)

func TestEncodedRequestBodyOnlyForTheRecordedDecodedBody(t *testing.T) {
	decoded := []byte(`{"model":"m"}`)
	ctx := WithEncodedRequestBody(context.Background(), decoded, []byte("gzip-bytes"), "gzip")
	if raw, encoding, ok := EncodedRequestBody(ctx, []byte(`{"model":"m"}`)); !ok || string(raw) != "gzip-bytes" || encoding != "gzip" {
		t.Fatalf("EncodedRequestBody(same body) = %q, %q, %v; want the recorded bytes", raw, encoding, ok)
	}
	if _, _, ok := EncodedRequestBody(ctx, []byte(`{"model":"rewritten"}`)); ok {
		t.Fatal("EncodedRequestBody(changed body) ok = true, want false")
	}
	if _, _, ok := EncodedRequestBody(context.Background(), decoded); ok {
		t.Fatal("EncodedRequestBody(no record) ok = true, want false")
	}
	if _, _, ok := EncodedRequestBody(WithEncodedRequestBody(context.Background(), decoded, nil, "gzip"), decoded); ok {
		t.Fatal("EncodedRequestBody(empty raw) ok = true, want false")
	}
}
