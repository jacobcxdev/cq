package dots

import "context"

func adoptDesktopRuntimeAfterUpgrade(ctx context.Context, current bool, stop func(context.Context) (bool, error), launch func(context.Context) error) error {
	if current {
		return nil
	}
	stopped, err := stop(ctx)
	if err != nil || !stopped {
		return err
	}
	return launch(ctx)
}
