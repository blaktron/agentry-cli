package harness

import (
	"context"
	"errors"
	"testing"
)

// Several calls may wait for permission at once. Each answer reaches the
// call it names, and calls that share an id are answered oldest first.
func TestEachPermissionAnswerReachesTheCallItNames(t *testing.T) {
	s := &server{}
	a := s.askPermission("a")
	b := s.askPermission("b")
	first := s.askPermission("same")
	second := s.askPermission("same")

	for _, answer := range []struct {
		id     string
		permit bool
	}{{"b", false}, {"same", true}, {"a", true}, {"same", false}} {
		if !s.answerPermission(answer.id, answer.permit) {
			t.Fatalf("no call %q was waiting", answer.id)
		}
	}
	if s.answerPermission("a", true) {
		t.Error("an answer was taken for a call already answered")
	}
	ctx := context.Background()
	for _, w := range []struct {
		name string
		wait func(context.Context) (bool, error)
		want bool
	}{{"a", a, true}, {"b", b, false}, {"the first of same", first, true}, {"the second of same", second, false}} {
		if got, err := w.wait(ctx); err != nil || got != w.want {
			t.Errorf("%s: %v %v, want %v", w.name, got, err, w.want)
		}
	}
}

// A wait that ends unanswered is no longer waiting: an answer for its id
// goes to the next call of that id, or to none.
func TestAPermissionWaitThatEndsIsForgotten(t *testing.T) {
	s := &server{}
	gone := s.askPermission("a")
	next := s.askPermission("a")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := gone(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("the ended wait: %v", err)
	}
	if !s.answerPermission("a", true) {
		t.Fatal("the call still waiting was not answered")
	}
	if ok, err := next(context.Background()); !ok || err != nil {
		t.Errorf("the call still waiting: %v %v", ok, err)
	}
	if s.answerPermission("a", true) {
		t.Error("an answer was taken with no call waiting")
	}
}
