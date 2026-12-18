package mio

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/service"
)

func TestLevels(t *testing.T) {
	for _, level := range []string{"info", "warn", "error", "disabled"} {
		t.Run(level, func(t *testing.T) {
			var buf bytes.Buffer
			t.Cleanup(func() { current.Store(nil) })
			ctx := context.Background()
			f, err := log.New(log.Options{Context: ctx, DefaultWriter: &buf, BaseTime: time.Now(), Options: option.LogOptions{Level: level, Disabled: level == "disabled"}})
			if err != nil {
				t.Fatal(err)
			}
			if err = f.Start(); err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			configureLog(service.ContextWith[log.Factory](ctx, f))
			runtimeLog{}.InfoContext(ctx, "starting TLS handshake", "peer", "test")
			runtimeLog{}.InfoContext(ctx, "QUIC handshake complete")
			runtimeLog{}.WarnContext(ctx, "dial failed", "stage", "handshake")
			runtimeLog{}.Error("connection error")
			s := buf.String()
			if strings.Contains(s, "TLS handshake") != (level == "info") || strings.Contains(s, "QUIC handshake") != (level == "info") || strings.Contains(s, "dial failed stage=handshake") != (level == "info" || level == "warn") || strings.Contains(s, "connection error") != (level != "disabled") {
				t.Fatalf("unexpected output %q", s)
			}
		})
	}
}
