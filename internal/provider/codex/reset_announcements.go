package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jacobcxdev/cq/internal/httputil"
)

// ResetAnnouncementSourceURL credits the public Codex Resets feed.
const ResetAnnouncementSourceURL = "https://codex-resets.com"

const resetAnnouncementsStatusURL = ResetAnnouncementSourceURL + "/api/v1/status"

// ResetAnnouncementClient reads public announcements without account credentials.
type ResetAnnouncementClient struct {
	HTTP httputil.Doer
}

// ScheduledGlobalReset returns the reported time of a dated, explicitly
// announced regular reset. A zero time means there is no such announcement.
func (c ResetAnnouncementClient) ScheduledGlobalReset(ctx context.Context) (time.Time, error) {
	if c.HTTP == nil {
		return time.Time{}, errors.New("reset announcement client unavailable")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resetAnnouncementsStatusURL, nil)
	if err != nil {
		return time.Time{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return time.Time{}, fmt.Errorf("read reset announcement: %w", err)
	}
	if resp == nil || resp.Body == nil {
		return time.Time{}, errors.New("reset announcement response unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return time.Time{}, fmt.Errorf("reset announcement status: HTTP %d", resp.StatusCode)
	}
	if resp.Request != nil && resp.Request.URL.String() != resetAnnouncementsStatusURL {
		return time.Time{}, errors.New("reset announcement was redirected")
	}
	body, err := httputil.ReadBody(resp.Body)
	if err != nil {
		return time.Time{}, fmt.Errorf("read reset announcement: %w", err)
	}

	var status struct {
		Data struct {
			Scheduled json.RawMessage `json:"scheduled_reset"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &status); err != nil || len(status.Data.Scheduled) == 0 {
		return time.Time{}, errors.New("invalid reset announcement status")
	}
	var scheduled *struct {
		Status       string          `json:"status"`
		Type         string          `json:"reset_type"`
		ScheduledFor json.RawMessage `json:"scheduled_for"`
		Source       struct {
			Type   string `json:"type"`
			Author string `json:"author"`
		} `json:"source"`
	}
	if err := json.Unmarshal(status.Data.Scheduled, &scheduled); err != nil {
		return time.Time{}, errors.New("invalid scheduled reset announcement")
	}
	if scheduled == nil {
		return time.Time{}, nil
	}
	if scheduled.Status != "scheduled" {
		return time.Time{}, errors.New("invalid scheduled reset status")
	}
	if scheduled.Type == "banked" || (scheduled.Type == "regular" && scheduled.Source.Type == "observed") {
		return time.Time{}, nil
	}
	if scheduled.Type != "regular" || scheduled.Source.Type != "x_post" || scheduled.Source.Author != "thsottiaux" {
		return time.Time{}, errors.New("unrecognised scheduled reset announcement")
	}
	var at time.Time
	if err := json.Unmarshal(scheduled.ScheduledFor, &at); err != nil || at.IsZero() {
		return time.Time{}, errors.New("invalid scheduled reset time")
	}
	return at.UTC(), nil
}
