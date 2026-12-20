package superadmin

import (
	"errors"
	"io"
	"os"
	"unicode/utf8"

	"golang.org/x/term"
)

// MaxAnswerBytes bounds one typed answer (a line or a password); nothing the command asks for is near
// it (a 254-byte login, a 72-byte password).
const MaxAnswerBytes = 1024

// ErrCancelled is a prompt that ended without an answer: end of input (Ctrl-D, a closed stdin) or
// Ctrl-C at a password prompt.
var ErrCancelled = errors.New("cancelled at the prompt")

// ErrAnswerTooLong is an answer longer than MaxAnswerBytes.
var ErrAnswerTooLong = errors.New("the answer is longer than 1024 bytes")

// ErrNotATerminal is a stdin that is not an interactive terminal: the command never reads a password
// from a pipe, a file or /dev/null.
var ErrNotATerminal = errors.New("stdin is not a terminal")

// Terminal is where the command asks its questions. The real one is NewTerminal; tests drive the
// command with their own.
type Terminal interface {
	// Say writes one line of text.
	Say(line string) error
	// ReadLine writes the prompt and reads one typed line (echoed), without its line ending.
	ReadLine(prompt string) (string, error)
	// ReadSecret writes the prompt and reads one typed line that is never echoed.
	ReadSecret(prompt string) (string, error)
}

// ttyTerminal reads an interactive terminal. Lines are read one byte at a time, so nothing typed ahead
// is buffered away from the next prompt (the secret prompt reads the same file descriptor).
type ttyTerminal struct {
	in  *os.File
	out io.Writer
	fd  int
}

// NewTerminal returns the terminal on in (prompts and lines to out); ErrNotATerminal when in is not an
// interactive terminal.
func NewTerminal(in *os.File, out io.Writer) (Terminal, error) {
	fd := int(in.Fd())
	if !term.IsTerminal(fd) {
		return nil, ErrNotATerminal
	}
	return &ttyTerminal{in: in, out: out, fd: fd}, nil
}

func (t *ttyTerminal) Say(line string) error {
	_, err := io.WriteString(t.out, line+"\n")
	return err
}

func (t *ttyTerminal) ReadLine(prompt string) (string, error) {
	if _, err := io.WriteString(t.out, prompt); err != nil {
		return "", err
	}
	var line []byte
	tooLong := false
	b := make([]byte, 1)
	for {
		n, err := t.in.Read(b)
		if n == 0 || err != nil {
			// End of input before the line ended (Ctrl-D, a closed terminal).
			return "", ErrCancelled
		}
		switch b[0] {
		case '\n':
			if tooLong {
				return "", ErrAnswerTooLong
			}
			if l := len(line); l > 0 && line[l-1] == '\r' {
				line = line[:l-1]
			}
			return string(line), nil
		default:
			if len(line) >= MaxAnswerBytes {
				tooLong = true // read on to the end of the line, keep nothing more
				continue
			}
			line = append(line, b[0])
		}
	}
}

// ReadSecret switches the terminal to raw mode for the answer: nothing is echoed and Ctrl-C arrives as
// a byte (0x03) instead of a signal, so the terminal state is restored on every way out without a
// signal handler. Backspace removes the last character; Enter ends the answer.
func (t *ttyTerminal) ReadSecret(prompt string) (string, error) {
	// Raw mode first: once the prompt shows, nothing typed is echoed.
	state, err := term.MakeRaw(t.fd)
	if err != nil {
		return "", err
	}
	_, promptErr := io.WriteString(t.out, prompt)
	var secret string
	var readErr error
	if promptErr == nil {
		secret, readErr = readRawSecret(t.in)
	}
	restoreErr := term.Restore(t.fd, state)
	// After the restore the terminal's output processing is on again: "\n" shows as a line end.
	_, newlineErr := io.WriteString(t.out, "\n")
	if err := errors.Join(promptErr, readErr, restoreErr, newlineErr); err != nil {
		if errors.Is(readErr, ErrCancelled) || errors.Is(readErr, ErrAnswerTooLong) {
			return "", readErr
		}
		return "", err
	}
	return secret, nil
}

// drainSecretLine reads and drops the rest of an over-long secret, up to Enter (or Ctrl-C, Ctrl-D, the
// end of input), and returns ErrAnswerTooLong.
func drainSecretLine(in io.Reader) error {
	b := make([]byte, 1)
	defer clear(b)
	for {
		n, err := in.Read(b)
		if n == 0 || err != nil {
			return ErrAnswerTooLong
		}
		switch b[0] {
		case '\r', '\n', 0x03, 0x04:
			return ErrAnswerTooLong
		}
	}
}

// readRawSecret reads one answer from a terminal in raw mode. The buffer is wiped before it returns.
func readRawSecret(in io.Reader) (string, error) {
	buf := make([]byte, 0, MaxAnswerBytes)
	// The capacity is never exceeded (ErrAnswerTooLong first), so this is the only backing array.
	defer clear(buf[:cap(buf)])
	b := make([]byte, 1)
	for {
		n, err := in.Read(b)
		if n == 0 || err != nil {
			return "", ErrCancelled
		}
		switch c := b[0]; c {
		case '\r', '\n':
			return string(buf), nil
		case 0x03, 0x04: // Ctrl-C, Ctrl-D
			return "", ErrCancelled
		case 0x7f, 0x08: // Backspace, Ctrl-H: drop the last character (a whole UTF-8 sequence)
			if len(buf) > 0 {
				_, size := utf8.DecodeLastRune(buf)
				buf = buf[:len(buf)-size]
			}
		default:
			if len(buf) >= MaxAnswerBytes {
				// Read on to the end of the line: keys left in the terminal would reach the shell that
				// started the command after it exits.
				return "", drainSecretLine(in)
			}
			buf = append(buf, c)
		}
	}
}
