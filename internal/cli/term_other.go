//go:build !(darwin || freebsd || openbsd || netbsd || dragonfly || linux || windows)

package cli

import (
	"context"
	"io"
)

// readSecretLine reads a single line from in on platforms without termios or Windows console APIs.
func readSecretLine(ctx context.Context, in io.Reader, out io.Writer, prompt string) (string, error) {
	if prompt != "" {
		_, _ = io.WriteString(out, prompt)
	}
	return readBoundedLine(ctx, in)
}
