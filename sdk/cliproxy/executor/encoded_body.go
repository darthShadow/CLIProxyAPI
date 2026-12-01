package executor

import (
	"bytes"
	"context"
)

type encodedRequestBodyContextKey struct{}

type encodedRequestBody struct {
	decoded  []byte
	raw      []byte
	encoding string
}

// WithEncodedRequestBody records a client's compressed request body and its
// Content-Encoding beside the decoded body the handler passes on. A path that
// forwards the client's request as sent reads it back with EncodedRequestBody.
func WithEncodedRequestBody(ctx context.Context, decoded, raw []byte, encoding string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(raw) == 0 || encoding == "" {
		return ctx
	}
	return context.WithValue(ctx, encodedRequestBodyContextKey{}, encodedRequestBody{decoded: decoded, raw: raw, encoding: encoding})
}

// EncodedRequestBody returns the client's compressed bytes and Content-Encoding
// when body is still the decoded body recorded with them. A body that changed
// after decoding has no compressed form, so ok is false.
func EncodedRequestBody(ctx context.Context, body []byte) (raw []byte, encoding string, ok bool) {
	if ctx == nil {
		return nil, "", false
	}
	recorded, found := ctx.Value(encodedRequestBodyContextKey{}).(encodedRequestBody)
	if !found || !bytes.Equal(recorded.decoded, body) {
		return nil, "", false
	}
	return recorded.raw, recorded.encoding, true
}
