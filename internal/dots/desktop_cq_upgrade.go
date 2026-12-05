package dots

import "context"

func adoptDesktopRuntimeAfterUpgrade(ctx context.Context, current bool, stop func(context.Context) (bool, error), launch func(context.Context) error) (bool, error) {
	if current {
		return true, nil
	}
	stopped, err := stop(ctx)
	if err != nil || !stopped {
		return false, err
	}
	err = launch(ctx)
	return err == nil, err
}
