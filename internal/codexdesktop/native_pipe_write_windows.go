//go:build windows

package codexdesktop

import (
	"context"
	"errors"
)

// Anonymous Windows pipes cannot set write deadlines. A cancelled call
// stops waiting, but only the broker may close the app's shared pipe.
func (p *nativePipe) writeFrame(ctx context.Context, data []byte) error {
	done := make(chan error, 1)
	go func() {
		defer func() {
			<-p.writing
			if recover() != nil {
				done <- errors.New("native debugger pipe write failed")
			}
		}()
		if err := ctx.Err(); err != nil {
			done <- err
			return
		}
		for len(data) > 0 {
			n, err := p.write.Write(data)
			if err != nil {
				done <- err
				return
			}
			data = data[n:]
		}
		done <- nil
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
