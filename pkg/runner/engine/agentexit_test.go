package engine

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/blaktron/agentry-cli/pkg/runner/dockerx"
	"github.com/blaktron/agentry-cli/pkg/runner/session"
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

// So does one whose agent is killed before it can take a first turn.
func TestASessionWhoseAgentIsKilledAsItStartsSaysSo(t *testing.T) {
	p, f := sessionFixture(t)
	happyFake(f)
	f.Foreground["-agent"] = &dockerx.FakeForeground{Handler: func(context.Context, dockerx.RunSpec, io.Reader, io.Writer, io.Writer) (int, error) {
		return dockerx.ExitKilled, nil
	}}
	_, err := StartSession(context.Background(), f, p)
	var ce *ClassifiedError
	if !errors.As(err, &ce) || ce.Code != ExitHarness || !strings.Contains(err.Error(), "its memory limit of "+p.limits().Memory) {
		t.Fatalf("err = %v, want exit %d and the memory limit", err, ExitHarness)
	}
}

// A client that ends the session as soon as a turn fails, before the
// session has been told its harness is gone, ends it as one whose harness
// exited: not as one the person left or finished.
func TestEndingRightAfterTheHarnessDiedIsTheHarnesssEnd(t *testing.T) {
	for _, finish := range []bool{false, true} {
		p, f := sessionFixture(t)
		happyFake(f)
		h := &fakeHarness{exitOnPrompt: true}
		f.Foreground["-agent"] = &dockerx.FakeForeground{Handler: h.handler}
		s, err := StartSession(context.Background(), f, p)
		if err != nil {
			t.Fatal(err)
		}
		// The exit is held until the client's End has chosen its reason.
		held := make(chan bool, 1)
		harnessExitHook = func() {
			for range 1000 {
				if ended, _ := s.Ended(); ended {
					held <- true
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			held <- false
		}
		t.Cleanup(func() { harnessExitHook = nil })
		_, done := collect(s)
		if err := s.Send(context.Background(), "hello"); err == nil {
			t.Fatal("a turn whose harness exited was answered")
		}
		env, err := s.End(context.Background(), finish)
		<-done
		if !<-held {
			t.Fatal("End did not end the session while the exit was held")
		}
		var ce *ClassifiedError
		if !errors.As(err, &ce) || ce.Code != ExitHarness || !strings.Contains(err.Error(), "agent exited before the session ended") {
			t.Errorf("finish %v: err = %v, want exit %d", finish, err, ExitHarness)
		}
		if _, reason := s.Ended(); reason != session.EndHarness || env.Status == "ok" {
			t.Errorf("finish %v: ended as %q with status %q", finish, reason, env.Status)
		}
	}
}
