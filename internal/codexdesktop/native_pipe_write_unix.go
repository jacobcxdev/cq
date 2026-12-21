//go:build !windows

package codexdesktop

import "context"

func (p *nativePipe) writeFrame(ctx context.Context, data []byte) error {
	defer func() { <-p.writing }()
	deadline, _ := ctx.Deadline()
	if err := p.write.SetWriteDeadline(deadline); err != nil {
		return err
	}
	for len(data) > 0 {
		n, err := p.write.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}
