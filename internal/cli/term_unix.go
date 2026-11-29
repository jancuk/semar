//go:build darwin || freebsd || openbsd || netbsd || dragonfly || linux

package cli

import (
	"context"
	"io"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

// readSecretLine reads a single line from in, disabling terminal echo when in is a TTY.
func readSecretLine(ctx context.Context, in io.Reader, out io.Writer, prompt string) (string, error) {
	if prompt != "" {
		_, _ = io.WriteString(out, prompt)
	}
	if f, ok := in.(*os.File); ok {
		fd := int(f.Fd())
		if termios, err := unix.IoctlGetTermios(fd, ioctlReadTermios); err == nil {
			noEcho := *termios
			noEcho.Lflag &^= unix.ECHO
			if setErr := unix.IoctlSetTermios(fd, ioctlWriteTermios, &noEcho); setErr == nil {
				var once sync.Once
				restore := func() {
					once.Do(func() {
						_ = unix.IoctlSetTermios(fd, ioctlWriteTermios, termios)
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
