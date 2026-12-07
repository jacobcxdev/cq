package resetcoord

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
)

// APICreditOrganisation pools the same Platform organisation across all
// devices and projects on an instance, independently of reset identity keys.
func APICreditOrganisation(instance, organisation string) string {
	digest := sha256.Sum256([]byte("cq/openai-api-credits/v1/" + instance + "/" + organisation))
	return hex.EncodeToString(digest[:])
}

type APICreditReserveRequest struct {
	Organisation    string `json:"organisation"`
	RequestID       string `json:"request_id"`
	AvailableMicros int64  `json:"available_micros"`
	CostMicros      int64  `json:"cost_micros"`
	ObservedAt      int64  `json:"observed_at"`
	ExpiresAt       int64  `json:"expires_at"`
}

type APICreditSettleRequest struct {
	Organisation string `json:"organisation"`
	RequestID    string `json:"request_id"`
	CostMicros   int64  `json:"cost_micros"`
}

type apiCreditReceipt struct {
	Reserved     bool   `json:"reserved"`
	Settled      bool   `json:"settled"`
	Organisation string `json:"organisation"`
	RequestID    string `json:"request_id"`
	CostMicros   int64  `json:"cost_micros"`
}

// ReserveAPICredit admits a single request only after a matching, durable receipt.
func (c *Client) ReserveAPICredit(ctx context.Context, request APICreditReserveRequest) error {
	if c.instance == "" {
		return ErrInstanceMismatch
	}
	receipt, err := post[apiCreditReceipt](ctx, c, "api-credit-reserve", request)
	if err != nil {
		return err
	}
	if !receipt.Reserved || receipt.Settled || receipt.Organisation != request.Organisation ||
		receipt.RequestID != request.RequestID || receipt.CostMicros != request.CostMicros {
		return errors.New("invalid API credit reservation receipt")
	}
	return nil
}

// SettleAPICredit retains the cost supported by final billable usage evidence.
func (c *Client) SettleAPICredit(ctx context.Context, request APICreditSettleRequest) error {
	if c.instance == "" {
		return ErrInstanceMismatch
	}
	receipt, err := post[apiCreditReceipt](ctx, c, "api-credit-settle", request)
	if err != nil {
		return err
	}
	if !receipt.Settled || receipt.Reserved || receipt.Organisation != request.Organisation ||
		receipt.RequestID != request.RequestID || receipt.CostMicros != request.CostMicros {
		return errors.New("invalid API credit settlement receipt")
	}
	return nil
}
