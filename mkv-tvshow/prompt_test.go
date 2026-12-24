package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// scriptedPrompter is a test double that returns pre-queued answers.
type scriptedPrompter struct {
	answers []string
	idx     int
	asked   []string // every prompt, answered or not
}

func (p *scriptedPrompter) Ask(prompt string) (string, error) {
	p.asked = append(p.asked, prompt)
	if p.idx >= len(p.answers) {
		return "", fmt.Errorf("prompter: queue exhausted after %d answers", p.idx)
	}
	ans := p.answers[p.idx]
	p.idx++
	return ans, nil
}

func TestScriptedPrompter_ReturnsAnswersInOrder(t *testing.T) {
	p := &scriptedPrompter{answers: []string{"first", "second"}}
	a1, _ := p.Ask("q1")
	a2, _ := p.Ask("q2")
	if a1 != "first" || a2 != "second" {
		t.Errorf("got %q, %q; want \"first\", \"second\"", a1, a2)
	}
}

func TestScriptedPrompter_ExhaustedReturnsError(t *testing.T) {
	p := &scriptedPrompter{answers: []string{"only"}}
	if _, err := p.Ask("q1"); err != nil {
		t.Fatal(err)
	}
	_, err := p.Ask("q2")
	if err == nil {
		t.Error("expected error when queue is exhausted")
	}
}

// Answers lose surrounding space, as stdin's did before.
func TestPrompter_Answers(t *testing.T) {
	cases := []struct{ input, want string }{{"y\n", "y"}, {" 12345 \r\n", "12345"}, {"\n", ""}, {"M", "M"}, {"  ", ""}}
	for _, tc := range cases {
		var w strings.Builder
		got, err := newPrompter(t.Context(), strings.NewReader(tc.input), &w).Ask("rename? ")
		if err != nil || got != tc.want {
			t.Errorf("answer %q = %q, %v; want %q", tc.input, got, err, tc.want)
		}
		if w.String() != "rename? " {
			t.Errorf("question written as %q", w.String())
		}
	}
}

// An answer typed with a modifier held (a control character) is asked again.
func TestPrompter_ModifierArtifactsAskAgain(t *testing.T) {
	var w strings.Builder
	got, err := newPrompter(t.Context(), strings.NewReader("y\x1b[A\ny\n"), &w).Ask("q ")
	if err != nil || got != "y" {
		t.Errorf("answer = %q, %v; want y", got, err)
	}
	if w.String() != "q q " {
		t.Errorf("questions written as %q, want the question twice", w.String())
	}
}

// EOF with no answer and no interrupt is an error.
func TestPrompter_EOF(t *testing.T) {
	if _, err := newPrompter(t.Context(), strings.NewReader(""), io.Discard).Ask("q"); !errors.Is(err, io.EOF) {
		t.Errorf("error = %v, want io.EOF", err)
	}
}

// Once input has ended, later prompts still print their question but return
// io.EOF at once: only the first waits for an interrupt.
func TestPrompter_EOFSticks(t *testing.T) {
	var w strings.Builder
	p := newPrompter(t.Context(), strings.NewReader("s"), &w)
	if got, err := p.Ask("1 "); got != "s" || err != nil {
		t.Fatalf("last line without a newline = %q, %v; want s", got, err)
	}
	start := time.Now()
	for _, q := range []string{"2 ", "3 ", "4 ", "5 "} {
		if _, err := p.Ask(q); !errors.Is(err, io.EOF) {
			t.Fatalf("Ask(%q) error = %v, want io.EOF", q, err)
		}
	}
	if d := time.Since(start); d > 2*eofGrace {
		t.Errorf("4 prompts after EOF took %v; want one eofGrace at most", d)
	}
	if w.String() != "1 2 3 4 5 " {
		t.Errorf("questions written as %q", w.String())
	}
}

// An interrupt stops a prompt that is waiting for an answer.
func TestPrompter_InterruptWhileWaiting(t *testing.T) {
	r, w := io.Pipe()
	t.Cleanup(func() { w.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)

	result := make(chan error, 1)
	go func() {
		_, err := newPrompter(ctx, r, io.Discard).Ask("q")
		result <- err
	}()
	if err := awaitErr(t, result); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// awaitErr returns result's error, failing the test if none comes in 5s.
func awaitErr(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting after the interrupt")
		return nil
	}
}

// An EOF that beats the interrupt it came from (Windows' Ctrl+C) is still
// reported as the interrupt.
func TestPrompter_EOFBeforeInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(eofGrace/5, cancel)

	if _, err := newPrompter(ctx, strings.NewReader(""), io.Discard).Ask("q"); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// A prompt after the interrupt asks nothing.
func TestPrompter_InterruptBeforeQuestion(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var w strings.Builder
	if _, err := newPrompter(ctx, strings.NewReader("r\n"), &w).Ask("q"); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if w.Len() != 0 {
		t.Errorf("question written as %q after the interrupt", w.String())
	}
}
