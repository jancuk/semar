//go:build windows

package cli

import (
	"context"
	"io"
	"os"
	"sync"

	"golang.org/x/sys/windows"
)

// readSecretLine reads a single line from in, disabling console echo when in is a Windows console.
func readSecretLine(ctx context.Context, in io.Reader, out io.Writer, prompt string) (string, error) {
	if prompt != "" {
		_, _ = io.WriteString(out, prompt)
	}
	if f, ok := in.(*os.File); ok {
		h := windows.Handle(f.Fd())
		var mode uint32
		if err := windows.GetConsoleMode(h, &mode); err == nil {
			if setErr := windows.SetConsoleMode(h, mode&^windows.ENABLE_ECHO_INPUT); setErr == nil {
				var once sync.Once
				restore := func() {
					once.Do(func() {
						_ = windows.SetConsoleMode(h, mode)
						_, _ = io.WriteString(out, "\n")
					})
				}
				defer restore()
				stop := context.AfterFunc(ctx, restore)
				defer stop()
			}
		}
	}
	return readBoundedLine(ctx, in)
}
