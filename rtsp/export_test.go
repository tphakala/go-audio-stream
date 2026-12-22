package rtsp

import (
	"context"
	"net"
)

// DialOver is Dial over a connection the test supplies. cfg.URL still has to
// parse, but nothing is resolved or connected.
func DialOver(ctx context.Context, cfg *Config, conn net.Conn) (*Client, error) {
	cp := *cfg
	cp.applyDefaults()
	tgt, err := parseTarget(&cp)
	if err != nil {
		return nil, err
	}
	return dialOver(ctx, &cp, conn, &tgt)
}

// CopyFrame is copyFrame for the external test package.
var CopyFrame = copyFrame
