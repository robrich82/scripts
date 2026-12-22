package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// Prompter prints a prompt and reads a line of user input. After an interrupt
// a blank answer would accept a default, so callers check ctx before acting
// on the answer.
type Prompter interface {
	Ask(prompt string) (string, error)
}

// eofGrace is how long a prompt that read EOF waits for the interrupt that
// may have caused it.
const eofGrace = 250 * time.Millisecond

type linePrompter struct {
	ctx context.Context
	r   *bufio.Reader
	w   io.Writer
	eof bool // input ended with no interrupt; no more reads
}

// newPrompter asks on w and reads answers from r until ctx is cancelled.
func newPrompter(ctx context.Context, r io.Reader, w io.Writer) *linePrompter {
	return &linePrompter{ctx: ctx, r: bufio.NewReader(r), w: w}
}

// Ask writes prompt and returns the answer without its line ending. Once ctx
// is cancelled it returns ctx's error without waiting for an answer. The
// first read that ends in EOF waits up to eofGrace for ctx to be cancelled;
// once input has ended, every later Ask returns io.EOF at once.
func (p *linePrompter) Ask(prompt string) (string, error) {
	if err := p.ctx.Err(); err != nil {
		return "", err
	}
	fmt.Fprint(p.w, prompt)
	if p.eof {
		return "", io.EOF
	}
	type answer struct {
		line string
		err  error
	}
	// The read can't be cancelled, so it runs on its own; after an interrupt
	// it is left blocked, and nothing reads stdin again.
	c := make(chan answer, 1)
	go func() {
		line, err := p.r.ReadString('\n')
		c <- answer{line, err}
	}()
	var a answer
	select {
	case <-p.ctx.Done():
		return "", p.ctx.Err()
	case a = <-c:
	}
	// On Windows a Ctrl+C at the prompt ends the read with EOF, which can
	// arrive before the signal does, so an EOF waits briefly for it.
	if errors.Is(a.err, io.EOF) {
		select {
		case <-p.ctx.Done():
		case <-time.After(eofGrace):
		}
	}
	if err := p.ctx.Err(); err != nil {
		return "", err
	}
	p.eof = errors.Is(a.err, io.EOF)
	// A last line without a newline is still an answer.
	if a.err != nil && (!p.eof || a.line == "") {
		return "", a.err
	}
	return strings.TrimRight(a.line, "\r\n"), nil
}

// confirmed reports whether ans is a yes to a y/N prompt: "y" or "yes", in
// any case. It lower-cases rather than using EqualFold, which takes "ſ" for "s".
func confirmed(ans string) bool {
	ans = strings.ToLower(strings.TrimSpace(ans))
	return ans == "y" || ans == "yes"
}
