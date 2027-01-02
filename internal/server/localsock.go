package server

import (
	"context"
	"net"
)

type localSocketKey struct{}

// LocalConnContext marks requests that arrived on the local socket; set it as the http.Server's
// ConnContext for localsock.Listen's listener.
func LocalConnContext(ctx context.Context, _ net.Conn) context.Context {
	return context.WithValue(ctx, localSocketKey{}, true)
}

func viaLocalSocket(ctx context.Context) bool {
	v, _ := ctx.Value(localSocketKey{}).(bool)
	return v
}
