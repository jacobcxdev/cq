package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/jacobcxdev/cq/internal/desktopnotify"
	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/provider/zai/zcode"
)

type zcodeOfferNotifications struct {
	accounts func() ([]zaiprov.Account, error)
	client   zcode.Client
	publish  func(context.Context, desktopnotify.Event) error
}

func (n zcodeOfferNotifications) poll(ctx context.Context) error {
	accounts, err := n.accounts()
	if err != nil {
		return errors.New("read saved ZCode browser logins")
	}
	var errorsFound error
	for _, account := range accounts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if account.OAuth == nil {
			continue
		}
		offers, err := zcodeClaimClient(n.client, account).PlanOffers(ctx, account.OAuth.AsSession())
		if err != nil {
			errorsFound = errors.Join(errorsFound, fmt.Errorf("read offers for %q: %w", account.Label, err))
			continue
		}
		label := account.Label
		if label == "" {
			label = account.ID
		}
		for _, offer := range offers {
			event := desktopnotify.Event{
				Kind:  desktopnotify.ZCodeOffer,
				Key:   account.ID + "\x00" + offer.CampaignID + "\x00" + offer.PlanID,
				Title: "ZCode Start Plan offer available",
				Body:  fmt.Sprintf("%s · %s\nOpen ZCode to claim.", offer.Name, label),
			}
			errorsFound = errors.Join(errorsFound, n.publish(ctx, event))
		}
	}
	return errorsFound
}
