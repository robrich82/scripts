package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// Prompter prints a prompt and reads a line of user input.
type Prompter interface {
	Ask(prompt string) (string, error)
}

// eofGrace is how long a prompt that read EOF waits for the interrupt that
// may have caused it.
const eofGrace = 250 * time.Millisecond

type stdinPrompter struct {
	ctx context.Context
	r   *bufio.Reader
	w   io.Writer
}

// newStdinPrompter asks on stdout and reads answers from stdin until ctx is
// cancelled.
func newStdinPrompter(ctx context.Context) *stdinPrompter {
	return newPrompter(ctx, os.Stdin, os.Stdout)
}

func newPrompter(ctx context.Context, r io.Reader, w io.Writer) *stdinPrompter {
	return &stdinPrompter{ctx: ctx, r: bufio.NewReader(r), w: w}
}

// Ask writes prompt and returns the trimmed answer. Once ctx is cancelled it
// returns ctx's error without waiting for an answer. A read that ends in EOF
// first waits up to eofGrace for ctx to be cancelled.
func (p *stdinPrompter) Ask(prompt string) (string, error) {
	if err := p.ctx.Err(); err != nil {
		return "", err
	}
	fmt.Fprint(p.w, prompt)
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
	// arrive before the signal does, so any EOF waits briefly for it.
	if errors.Is(a.err, io.EOF) {
		select {
		case <-p.ctx.Done():
		case <-time.After(eofGrace):
		}
	}
	if err := p.ctx.Err(); err != nil {
		return "", err
	}
	// A last line without a newline is still an answer.
	if a.err != nil && (!errors.Is(a.err, io.EOF) || a.line == "") {
		return "", a.err
	}
	return strings.TrimSpace(a.line), nil
}
