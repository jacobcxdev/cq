package resetcoord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/httputil"
)

// Client connects to one coordinator origin. Redirects are unacceptable
// because the enrolled device credential and mutations belong to that origin.
type Client struct {
	instance string
	endpoint string
	token    string
	http     *http.Client
}

// New constructs a coordinator client. A caller may supply a transport and
// trust configuration, but this client always owns its redirect and timeout policy.
func New(endpoint, token string, transportClient *http.Client) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" || u.Opaque != "" ||
		u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || strings.Contains(endpoint, "#") {
		return nil, errors.New("reset coordinator endpoint must be an HTTPS origin")
	}
	if len(token) > 256 || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("invalid reset coordinator credential format")
	}
	h := httputil.NewClient(5*time.Second, "reset-coordinator/v1")
	if transportClient != nil {
		h.Transport = transportClient.Transport
		if transportClient.Timeout > 0 && transportClient.Timeout < h.Timeout {
			h.Timeout = transportClient.Timeout
		}
	}
	h.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{endpoint: u.Scheme + "://" + u.Host, token: token, http: h}, nil
}

const instanceHeader = "CQ-Reset-Instance"

var ErrInstanceMismatch = errors.New("reset coordinator instance identity mismatch")

// BindInstance returns a client bound to the deployment that issued the device
// credential. It leaves the original client available for unbound operator calls.
func (c *Client) BindInstance(id string) (*Client, error) {
	if len(id) == 0 || len(id) > 128 {
		return nil, ErrInstanceMismatch
	}
	for _, char := range id {
		if !('0' <= char && char <= '9' || 'A' <= char && char <= 'Z' || 'a' <= char && char <= 'z' || char == '-' || char == '_') {
			return nil, ErrInstanceMismatch
		}
	}
	bound := *c
	bound.instance = id
	return &bound, nil
}

type RemoteError struct {
	Status int
	Code   string
}

func (e *RemoteError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("reset coordinator denied request (%d, %s)", e.Status, e.Code)
	}
	return fmt.Sprintf("reset coordinator denied request (%d)", e.Status)
}

func (c *Client) Read(ctx context.Context, etag string) (Snapshot, error) {
	var snapshot Snapshot
	status, responseETag, err := c.exchange(ctx, http.MethodGet, "state", etag, nil, &snapshot.State)
	snapshot.ETag = responseETag
	snapshot.NotModified = status == http.StatusNotModified
	if snapshot.NotModified && snapshot.ETag == "" {
		snapshot.ETag = etag
	}
	return snapshot, err
}

func (c *Client) Observe(ctx context.Context, request ObserveRequest) (State, error) {
	if request.Accounts == nil {
		request.Accounts = []Observation{}
	}
	request.Accounts = slices.Clone(request.Accounts)
	for i := range request.Accounts {
		if request.Accounts[i].Grants == nil {
			request.Accounts[i].Grants = []Grant{}
		}
	}
	return post[State](ctx, c, "observations", request)
}

func (c *Client) SetHint(ctx context.Context, request HintRequest) (State, error) {
	if request.Hint != nil && !request.Hint.Valid() {
		return State{}, errors.New("invalid shared workload hint")
	}
	return post[State](ctx, c, "hint", request)
}

func (c *Client) Lease(ctx context.Context) (State, error) {
	return post[State](ctx, c, "lease", struct{}{})
}

func (c *Client) Publish(ctx context.Context, request PublishRequest) (State, error) {
	if request.Actions == nil {
		request.Actions = []Action{}
	}
	return post[State](ctx, c, "plan", request)
}

func (c *Client) EditPolicy(ctx context.Context, policy Policy) (State, error) {
	// Empty sets are represented as arrays in the coordinator contract.
	if policy.AllowedGrants == nil {
		policy.AllowedGrants = []GrantRef{}
	}
	if policy.Holds == nil {
		policy.Holds = []GrantRef{}
	}
	if policy.Pins == nil {
		policy.Pins = []Pin{}
	}
	return post[State](ctx, c, "policy", policy)
}

func (c *Client) Invite(ctx context.Context, request InviteRequest) (InviteCode, error) {
	if request.Accounts == nil {
		request.Accounts = []string{}
	}
	return post[InviteCode](ctx, c, "enrolment", request)
}

func (c *Client) Enrol(ctx context.Context, request EnrolRequest) (Enrolment, error) {
	return post[Enrolment](ctx, c, "enrol", request)
}

func (c *Client) Activate(ctx context.Context) (State, error) {
	return post[State](ctx, c, "activate", struct{}{})
}

// Expand authorises a larger portfolio on a paused coordinator. Devices must
// still confirm their inventories before the next planning lease.
func (c *Client) Expand(ctx context.Context, id string, accounts []string) error {
	if c.instance != "" && c.instance != id {
		return ErrInstanceMismatch
	}
	bound, err := c.BindInstance(id)
	if err != nil {
		return err
	}
	accounts = slices.Clone(accounts)
	slices.Sort(accounts)
	state, err := post[State](ctx, bound, "expand", struct {
		InstanceID string   `json:"instance_id"`
		Accounts   []string `json:"accounts"`
	}{id, accounts})
	if err != nil {
		return err
	}
	if state.InstanceID != id {
		return ErrInstanceMismatch
	}
	if state.Retired || state.Policy.Enabled || !state.RosterMismatch || !slices.Equal(state.Accounts, accounts) {
		return errors.New("invalid reset coordinator expansion receipt")
	}
	return nil
}

// Retire permanently closes an exact, paused instance to shared execution.
func (c *Client) Retire(ctx context.Context, id string) (State, error) {
	if c.instance != "" && c.instance != id {
		return State{}, ErrInstanceMismatch
	}
	bound, err := c.BindInstance(id)
	if err != nil {
		return State{}, err
	}
	state, err := post[State](ctx, bound, "retire", struct {
		InstanceID string `json:"instance_id"`
	}{InstanceID: id})
	if err != nil {
		return State{}, err
	}
	if state.InstanceID != id {
		return State{}, ErrInstanceMismatch
	}
	if !state.Retired || state.Policy.Enabled {
		return State{}, errors.New("invalid reset coordinator retirement receipt")
	}
	return state, nil
}

func (c *Client) Revoke(ctx context.Context, device string) (State, error) {
	return post[State](ctx, c, "revoke", struct {
		Device string `json:"device"`
	}{Device: device})
}

type claimResponse struct {
	Claim Claim `json:"claim"`
}

func (c *Client) Reserve(ctx context.Context, request ReserveRequest) (Claim, error) {
	response, err := post[claimResponse](ctx, c, "reserve", request)
	if err != nil {
		return Claim{}, err
	}
	claim := response.Claim
	if claim.ID == "" || claim.Device == "" || claim.State != Reserved ||
		claim.Account != request.Account || claim.Grant != request.Grant || claim.RequestID != request.RequestID {
		return Claim{}, errors.New("invalid reset coordinator reservation receipt")
	}
	return claim, nil
}

func (c *Client) Arm(ctx context.Context, request ArmRequest) (Claim, error) {
	response, err := post[claimResponse](ctx, c, "arm", request)
	if err != nil {
		return Claim{}, err
	}
	claim := response.Claim
	if claim.ID == "" || claim.ID != request.ClaimID || claim.State != Armed || claim.ResetAt != request.ResetAt {
		return Claim{}, errors.New("invalid reset coordinator arm receipt")
	}
	return claim, nil
}

func (c *Client) Complete(ctx context.Context, request CompleteRequest) (Claim, error) {
	response, err := post[claimResponse](ctx, c, "complete", request)
	if err != nil {
		return Claim{}, err
	}
	claim := response.Claim
	if claim.ID == "" || claim.ID != request.ClaimID || claim.Outcome != request.Outcome ||
		(request.ResetAt != 0 && claim.ResultResetAt != request.ResetAt) {
		return Claim{}, errors.New("invalid reset coordinator completion receipt")
	}
	return claim, nil
}

func post[T any](ctx context.Context, c *Client, path string, data any) (T, error) {
	var response T
	_, _, err := c.exchange(ctx, http.MethodPost, path, "", data, &response)
	return response, err
}

func (c *Client) exchange(ctx context.Context, method, path, etag string, data, target any) (int, string, error) {
	var body []byte
	if data != nil {
		var err error
		body, err = json.Marshal(data)
		if err != nil {
			return 0, "", errors.New("encode reset coordinator request")
		}
		if len(body) > httputil.MaxResponseBody {
			return 0, "", errors.New("reset coordinator request exceeds size limit")
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+"/v1/"+path, bytes.NewReader(body))
	if err != nil {
		return 0, "", errors.New("prepare reset coordinator request")
	}
	if c.token != "" && path != "enrol" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.instance != "" {
		req.Header.Set(instanceHeader, c.instance)
	}
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	response, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, "", ctx.Err()
		}
		return 0, "", errors.New("reset coordinator unavailable")
	}
	defer response.Body.Close()
	status, tag := response.StatusCode, response.Header.Get("ETag")
	if c.instance != "" && (status >= 200 && status < 300 || status == http.StatusNotModified) {
		instances := response.Header.Values(instanceHeader)
		if len(instances) != 1 || instances[0] != c.instance {
			return status, "", ErrInstanceMismatch
		}
	}
	if status == http.StatusNotModified && method == http.MethodGet && etag != "" {
		return status, tag, nil
	}
	wire, err := httputil.ReadBody(response.Body)
	if err != nil {
		return status, "", fmt.Errorf("read reset coordinator response: %w", err)
	}
	if status < 200 || status >= 300 {
		var failure struct {
			Code string `json:"error"`
		}
		_ = json.Unmarshal(wire, &failure)
		return status, "", &RemoteError{Status: status, Code: publicErrorCode(failure.Code)}
	}
	if err := json.Unmarshal(wire, target); err != nil {
		return status, "", errors.New("decode reset coordinator response")
	}
	return status, tag, nil
}

func publicErrorCode(code string) string {
	if len(code) > 64 {
		return ""
	}
	for _, char := range code {
		if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '_' {
			return ""
		}
	}
	return code
}
