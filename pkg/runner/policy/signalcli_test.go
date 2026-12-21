package policy

import (
	"strings"
	"testing"
)

func TestSignalCLIImageIsPinnedByDigest(t *testing.T) {
	if !PinnedByDigest(DefaultSignalCLIImage) {
		t.Fatalf("DefaultSignalCLIImage %q is not pinned by digest", DefaultSignalCLIImage)
	}
	if got := (Images{}).SignalCLIImage(); got != DefaultSignalCLIImage {
		t.Fatalf("an unset images.signalCli = %q, want the default", got)
	}
	own := "registry.example/signal-cli:1@sha256:" + strings.Repeat("ab", 32)
	if got := (Images{SignalCLI: own}).SignalCLIImage(); got != own {
		t.Fatalf("images.signalCli = %q, want the policy's", got)
	}
}

func TestSignalCLIImageOfAPolicyMustBePinnedByDigest(t *testing.T) {
	p := Default()
	p.Images.SignalCLI = "registry.example/signal-cli:latest"
	if err := p.Validate(); err == nil {
		t.Fatal("a signal-cli image with no digest passed validation")
	}
	p.Images.SignalCLI = DefaultSignalCLIImage
	if err := p.Validate(); err != nil {
		t.Fatalf("the default signal-cli image: %v", err)
	}
}
