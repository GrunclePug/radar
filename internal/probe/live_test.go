//go:build live

package probe

import (
	"context"
	"testing"
	"time"
)

// Asks the CLIs installed here: go test -tags live -run Live ./internal/probe
func TestLive(t *testing.T) {
	for _, p := range []string{"claude", "codex", "gemini"} {
		start := time.Now()
		u, err := CLIs{t.TempDir()}.Usage(context.Background(), p, time.Now())
		if err != nil {
			t.Errorf("%s: %v", p, err)
		}
		t.Logf("%s in %s: %+v", p, time.Since(start).Round(time.Millisecond), u)
	}
	v, err := CLIs{t.TempDir()}.Versions(context.Background())
	t.Log(v, err)
}
