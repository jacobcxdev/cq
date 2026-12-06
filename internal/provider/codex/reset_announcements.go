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

// GlobalResetStatus separates a dated forecast from the feed's latest executed
// regular reset. A scheduled reset passing its time does not confirm execution.
type GlobalResetStatus struct {
	ScheduledAt time.Time
	Executed    *ExecutedGlobalReset
}

type ExecutedGlobalReset struct {
	ID         string    `json:"id"`
	ReportedAt time.Time `json:"reported_at"`
}

// ScheduledGlobalReset returns the reported time of a dated, explicitly
// announced regular reset. A zero time means there is no such announcement.
func (c ResetAnnouncementClient) ScheduledGlobalReset(ctx context.Context) (time.Time, error) {
	status, err := c.GlobalResetStatus(ctx)
	return status.ScheduledAt, err
}

func (c ResetAnnouncementClient) GlobalResetStatus(ctx context.Context) (GlobalResetStatus, error) {
	if c.HTTP == nil {
		return GlobalResetStatus{}, errors.New("reset announcement client unavailable")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resetAnnouncementsStatusURL, nil)
	if err != nil {
		return GlobalResetStatus{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return GlobalResetStatus{}, fmt.Errorf("read reset announcement: %w", err)
	}
	if resp == nil || resp.Body == nil {
		return GlobalResetStatus{}, errors.New("reset announcement response unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return GlobalResetStatus{}, fmt.Errorf("reset announcement status: HTTP %d", resp.StatusCode)
	}
	if resp.Request != nil && (resp.Request.URL == nil || resp.Request.URL.String() != resetAnnouncementsStatusURL) {
		return GlobalResetStatus{}, errors.New("reset announcement was redirected")
	}
	body, err := httputil.ReadBody(resp.Body)
	if err != nil {
		return GlobalResetStatus{}, fmt.Errorf("read reset announcement: %w", err)
	}

	var status struct {
		Data struct {
			Scheduled json.RawMessage `json:"scheduled_reset"`
			Latest    json.RawMessage `json:"latest_reset"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &status); err != nil || len(status.Data.Scheduled) == 0 {
		return GlobalResetStatus{}, errors.New("invalid reset announcement status")
	}
	at, err := parseScheduledGlobalReset(status.Data.Scheduled)
	if err != nil {
		return GlobalResetStatus{}, err
	}
	return GlobalResetStatus{ScheduledAt: at, Executed: parseExecutedGlobalReset(status.Data.Latest)}, nil
}

func parseScheduledGlobalReset(raw json.RawMessage) (time.Time, error) {
	var scheduled *struct {
		Status       string          `json:"status"`
		Type         string          `json:"reset_type"`
		ScheduledFor json.RawMessage `json:"scheduled_for"`
		Source       struct {
			Type   string `json:"type"`
			Author string `json:"author"`
		} `json:"source"`
	}
	if err := json.Unmarshal(raw, &scheduled); err != nil {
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

func parseExecutedGlobalReset(raw json.RawMessage) *ExecutedGlobalReset {
	var latest struct {
		ID          string    `json:"id"`
		Type        string    `json:"reset_type"`
		Status      string    `json:"status"`
		AnnouncedAt time.Time `json:"announced_at"`
		Source      struct {
			Type   string `json:"type"`
			Author string `json:"author"`
		} `json:"source"`
	}
	// The public API defines latest_reset as the latest executed reset even
	// though the date field is named announced_at.
	if json.Unmarshal(raw, &latest) != nil || latest.Type != "regular" || latest.Status != "" ||
		!validExecutedResetID(latest.ID) || latest.AnnouncedAt.IsZero() {
		return nil
	}
	if latest.Source.Type != "observed" && (latest.Source.Type != "x_post" || latest.Source.Author != "thsottiaux") {
		return nil
	}
	return &ExecutedGlobalReset{ID: latest.ID, ReportedAt: latest.AnnouncedAt.UTC()}
}

func validExecutedResetID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
