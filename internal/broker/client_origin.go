package broker

import "context"

// ClientOrigin identifies a logical client for attribution, never authorization.
// ID must be stable across requests. Location is an optional display reference;
// neither field should contain credentials, prompts or other private content.
type ClientOrigin struct {
	Kind     string `json:"kind"`
	ID       string `json:"id"`
	Location string `json:"location,omitempty"`
}

type clientOriginKey struct{}

func WithClientOrigin(ctx context.Context, origin ClientOrigin) context.Context {
	return context.WithValue(ctx, clientOriginKey{}, origin)
}

func ClientOriginFrom(ctx context.Context) ClientOrigin {
	origin, _ := ctx.Value(clientOriginKey{}).(ClientOrigin)
	return origin
}
