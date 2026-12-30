package transport

import "context"

type extraHeadersKey struct{}

// WithHTTPExtraHeaders attaches the repository's URL-matched headers to a
// single handshake, independently of the client's credential sources.
func WithHTTPExtraHeaders(ctx context.Context, values []string) context.Context {
	if len(values) == 0 {
		return ctx
	}
	return context.WithValue(ctx, extraHeadersKey{}, values)
}

// HTTPExtraHeaders returns the header lines selected for this handshake.
func HTTPExtraHeaders(ctx context.Context) []string {
	values, _ := ctx.Value(extraHeadersKey{}).([]string)
	return values
}
