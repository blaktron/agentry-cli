package adapter

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

type harnessStdio struct {
	io.Reader
	io.WriteCloser
}

// Every session that reads its harness line by line says a line was too
// long when that is what stopped it, and not that the harness ended.
func TestSessionsSayALineWasTooLong(t *testing.T) {
	for _, name := range []string{DefaultName, AgentryHarnessAdapterName, ClaudeAdapterName, CodexAdapterName} {
		t.Run(name, func(t *testing.T) {
			ad, err := Get(name)
			if err != nil {
				t.Fatal(err)
			}
			toHarnessR, toHarnessW := io.Pipe()
			fromHarnessR, fromHarnessW := io.Pipe()
			go func() { _, _ = io.Copy(io.Discard, toHarnessR) }()
			go func() {
				piece := bytes.Repeat([]byte("a"), 1<<20)
				for range MaxLine>>20 + 1 {
					if _, err := fromHarnessW.Write(piece); err != nil {
						return
					}
				}
			}()
			drv, err := ad.Session(context.Background(), harnessStdio{Reader: fromHarnessR, WriteCloser: toHarnessW}, SessionOptions{})
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				for range drv.Events() {
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			// Claude Code is asked nothing at a new session's start, so its
			// first turn is what waits.
			err = drv.Start(ctx)
			if name == ClaudeAdapterName && err == nil {
				_, err = drv.Prompt(ctx, "hello")
			}
			if !errors.Is(err, ErrLineTooLong) {
				t.Errorf("err = %v, want %v", err, ErrLineTooLong)
			}
			_ = fromHarnessR.Close()
			_ = drv.Close()
		})
	}
}
