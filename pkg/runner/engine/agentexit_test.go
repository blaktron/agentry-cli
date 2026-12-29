package engine

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
)

// An agent container that is killed is the harness's failure, with its
// stderr, and says what most likely killed it and which setting bounds it.
func TestAnAgentKilledForMemorySaysSo(t *testing.T) {
	p, f := fixture(t)
	f.Foreground = map[string]*dockerx.FakeForeground{
		"-probe": {ExitCode: 0},
		"-agent": {Stderr: "loading the model's answer\n", ExitCode: dockerx.ExitKilled},
	}
	_, err := Run(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitHarness {
		t.Fatalf("err = %v, want exit %d", err, ExitHarness)
	}
	for _, want := range []string{"agent exited 137", "its memory limit of " + p.limits().Memory, "docker.limits.memory", "loading the model's answer"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
}

// A session whose agent is killed during a turn ends with the same words.
func TestASessionWhoseAgentIsKilledSaysSo(t *testing.T) {
	p, f := sessionFixture(t)
	happyFake(f)
	h := &fakeHarness{exitOnPrompt: true}
	f.Foreground["-agent"] = &dockerx.FakeForeground{Handler: func(ctx context.Context, r dockerx.RunSpec, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		code, err := h.handler(ctx, r, stdin, stdout, stderr)
		if code == 1 {
			code = dockerx.ExitKilled
		}
		return code, err
	}}
	s, err := StartSession(context.Background(), f, p)
	if err != nil {
		t.Fatal(err)
	}
	_, done := collect(s)
	if err := s.Send(context.Background(), "hello"); err == nil {
		t.Fatal("a turn whose harness was killed was answered")
	}
	_, err = s.End(context.Background(), false)
	<-done
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitHarness || !strings.Contains(err.Error(), "its memory limit of "+p.limits().Memory) {
		t.Fatalf("err = %v, want exit %d and the memory limit", err, ExitHarness)
	}
}
