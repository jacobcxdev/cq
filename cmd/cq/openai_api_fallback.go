package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/platformcredits"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/resetcoord"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

const openAIAPIOrigin = "https://api.openai.com"
const openAIAPIFallbackTimeout = 5 * time.Minute

var (
	errOpenAIAPICreditUnavailable = errors.New("OpenAI Platform credit could not be reserved")
	openAIAPIProjectID            = regexp.MustCompile(`^proj_[A-Za-z0-9_-]{1,96}$`)
	openAIAPIProjectKey           = regexp.MustCompile(`^sk-(proj|svcacct)-[A-Za-z0-9_-]+$`)
)

type openAIAPIFallbackAccount struct {
	Profile      string `json:"profile"`
	ProjectID    string `json:"project_id"`
	Organization string `json:"-"`
}

type openAIAPICreditLedger interface {
	ReserveAPICredit(context.Context, resetcoord.APICreditReserveRequest) error
	SettleAPICredit(context.Context, resetcoord.APICreditSettleRequest) error
}

type openAIAPIFallback struct {
	accounts       []openAIAPIFallbackAccount
	readKey        func(string) (string, error)
	resolveAccount func(context.Context, openAIAPIFallbackAccount) (openAIAPIFallbackAccount, string, error)
	readBalance    func(context.Context, string) (platformcredits.Reading, error)
	authority      func() (openAIAPICreditLedger, string, error)
	client         httputil.Doer
	now            func() time.Time
}

func configuredOpenAIAPIFallback(fsys fsutil.FileSystem, roots userdirs.Roots, version, goos string) (*openAIAPIFallback, error) {
	const settingsName = "openai-api-fallback.json"
	directory := roots.Config
	if goos == "windows" {
		directory = roots.State
	}
	data, err := fsutil.ReadSecureFile(fsys, filepath.Join(directory, settingsName), 4096)
	if goos == "windows" && errors.Is(err, os.ErrNotExist) {
		// Legacy Windows settings and keys stay together in the roaming directory.
		directory = roots.Config
		data, err = fsutil.ReadSecureFile(fsys, filepath.Join(directory, settingsName), 4096)
	}
	profiles := newPlatformCreditProfiles(fsys, roots.State)
	if errors.Is(err, os.ErrNotExist) {
		discovered := discoverConnectedPlatformFallbackAccounts(profiles)
		if len(discovered) == 0 {
			return nil, nil
		}
		return newKeychainOpenAIAPIFallback(discovered, profiles, roots, version), nil
	}
	if err != nil {
		return nil, errors.New("cannot read private OpenAI API fallback settings")
	}
	var settings struct {
		Accounts []openAIAPIFallbackAccount `json:"accounts"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&settings) != nil || decoder.Decode(new(any)) != io.EOF || len(settings.Accounts) > 8 {
		return nil, errors.New("invalid OpenAI API fallback settings")
	}
	if len(settings.Accounts) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(settings.Accounts))
	for _, account := range settings.Accounts {
		if !platformCreditProfileName.MatchString(account.Profile) || !openAIAPIProjectID.MatchString(account.ProjectID) || seen[account.Profile] {
			return nil, errors.New("invalid OpenAI API fallback account")
		}
		seen[account.Profile] = true
	}

	client := httputil.NewClient(openAIAPIFallbackTimeout, version)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	fallback := &openAIAPIFallback{
		accounts: settings.Accounts,
		client:   client,
		now:      time.Now,
		readKey: func(profile string) (string, error) {
			key, err := fsutil.ReadSecureFile(fsys, filepath.Join(directory, "openai-api-"+profile+".key"), 4096)
			if err != nil {
				return "", errOpenAIAPICreditUnavailable
			}
			defer clear(key)
			key = bytes.TrimSpace(key)
			if !openAIAPIProjectKey.Match(key) {
				return "", errOpenAIAPICreditUnavailable
			}
			return string(key), nil
		},
		readBalance: func(ctx context.Context, profile string) (platformcredits.Reading, error) {
			result, err := profiles.readProfile(ctx, profile)
			if err != nil || result.Status != "available" || result.Reading == nil {
				return platformcredits.Reading{}, errOpenAIAPICreditUnavailable
			}
			return *result.Reading, nil
		},
		authority: func() (openAIAPICreditLedger, string, error) {
			config, err := loadSharedResetConfig(roots)
			if err != nil || config == nil {
				return nil, "", errOpenAIAPICreditUnavailable
			}
			coordinator, err := config.Client(nil)
			if err != nil {
				return nil, "", errOpenAIAPICreditUnavailable
			}
			return coordinator, config.InstanceID, nil
		},
	}
	return fallback, nil
}

func discoverConnectedPlatformFallbackAccounts(profiles platformCreditProfiles) []openAIAPIFallbackAccount {
	if profiles.root == "" || profiles.root == "platform-credits" {
		return nil
	}
	names, err := profiles.listProfiles()
	if err != nil || len(names) == 0 {
		return nil
	}
	var accounts []openAIAPIFallbackAccount
	for _, name := range names {
		account, loadErr := loadPlatformCreditAccount(profiles.fs, filepath.Join(profiles.root, platformCreditProfilePrefix+name, "account.json"))
		if loadErr != nil || !platformCreditOrganization.MatchString(account.Organization) {
			continue
		}
		if !openAIAPIProjectID.MatchString(account.ProjectID) &&
			(profiles.loadSession == nil || profiles.provisionKey == nil || profiles.storeAPIKey == nil) {
			continue
		}
		accounts = append(accounts, openAIAPIFallbackAccount{
			Profile:      name,
			ProjectID:    account.ProjectID,
			Organization: account.Organization,
		})
		if len(accounts) >= 8 {
			break
		}
	}
	return accounts
}

func newKeychainOpenAIAPIFallback(accounts []openAIAPIFallbackAccount, profiles platformCreditProfiles, roots userdirs.Roots, version string) *openAIAPIFallback {
	var provisionMu sync.Mutex
	resolvedProjects := make(map[string]string, len(accounts))
	orgs := make(map[string]string, len(accounts))
	for _, account := range accounts {
		orgs[account.Profile] = account.Organization
		if openAIAPIProjectID.MatchString(account.ProjectID) {
			resolvedProjects[account.Profile] = account.ProjectID
		}
	}
	readStoredKey := func(profile string) (string, error) {
		org := orgs[profile]
		if org == "" || profiles.loadAPIKey == nil {
			return "", errOpenAIAPICreditUnavailable
		}
		key, err := profiles.loadAPIKey(profile + "/" + org)
		if err != nil {
			return "", errOpenAIAPICreditUnavailable
		}
		trimmed := bytes.TrimSpace([]byte(key))
		defer clear(trimmed)
		if !openAIAPIProjectKey.Match(trimmed) {
			return "", errOpenAIAPICreditUnavailable
		}
		return string(trimmed), nil
	}
	client := httputil.NewClient(openAIAPIFallbackTimeout, version)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &openAIAPIFallback{
		accounts: accounts,
		client:   client,
		now:      time.Now,
		readKey:  readStoredKey,
		resolveAccount: func(ctx context.Context, account openAIAPIFallbackAccount) (openAIAPIFallbackAccount, string, error) {
			provisionMu.Lock()
			projectID := resolvedProjects[account.Profile]
			provisionMu.Unlock()
			if openAIAPIProjectID.MatchString(projectID) {
				if key, err := readStoredKey(account.Profile); err == nil {
					account.ProjectID = projectID
					return account, key, nil
				}
			}
			if profiles.loadSession == nil || profiles.provisionKey == nil || profiles.storeAPIKey == nil {
				return account, "", errOpenAIAPICreditUnavailable
			}
			provisionMu.Lock()
			defer provisionMu.Unlock()
			if projectID = resolvedProjects[account.Profile]; openAIAPIProjectID.MatchString(projectID) {
				if key, err := readStoredKey(account.Profile); err == nil {
					account.ProjectID = projectID
					return account, key, nil
				}
			}
			org := orgs[account.Profile]
			if !platformCreditOrganization.MatchString(org) {
				return account, "", errOpenAIAPICreditUnavailable
			}
			scope := account.Profile + "/" + org
			rawSession, err := profiles.loadSession(scope)
			if err != nil {
				return account, "", errOpenAIAPICreditUnavailable
			}
			state, err := decodePlatformCreditSession(rawSession)
			if err != nil || state.Billing == "" {
				return account, "", errOpenAIAPICreditUnavailable
			}
			provisioned, err := profiles.provisionKey(ctx, org, state.Billing, projectID, nil)
			if err != nil || !openAIAPIProjectID.MatchString(provisioned.ProjectID) || !openAIAPIProjectKey.MatchString(provisioned.Key) {
				return account, "", errOpenAIAPICreditUnavailable
			}
			if err := profiles.storeAPIKey(scope, provisioned.Key); err != nil {
				return account, "", errOpenAIAPICreditUnavailable
			}
			resolvedProjects[account.Profile] = provisioned.ProjectID
			account.ProjectID = provisioned.ProjectID
			accountPath := filepath.Join(profiles.root, platformCreditProfilePrefix+account.Profile, "account.json")
			if stored, loadErr := loadPlatformCreditAccount(profiles.fs, accountPath); loadErr == nil {
				stored.ProjectID = provisioned.ProjectID
				if data, marshalErr := json.Marshal(stored); marshalErr == nil {
					_ = fsutil.SecureAtomicWrite(profiles.fs, accountPath, data)
				}
			}
			return account, provisioned.Key, nil
		},
		readBalance: func(ctx context.Context, profile string) (platformcredits.Reading, error) {
			result, err := profiles.readProfile(ctx, profile)
			if err != nil || result.Status != "available" || result.Reading == nil {
				return platformcredits.Reading{}, errOpenAIAPICreditUnavailable
			}
			return *result.Reading, nil
		},
		authority: func() (openAIAPICreditLedger, string, error) {
			config, err := loadSharedResetConfig(roots)
			if err != nil || config == nil {
				return nil, "", errOpenAIAPICreditUnavailable
			}
			coordinator, err := config.Client(nil)
			if err != nil {
				return nil, "", errOpenAIAPICreditUnavailable
			}
			return coordinator, config.InstanceID, nil
		},
	}
}

// A nil response means CQ can safely return the original subscription error.
// A non-nil response means dispatch was attempted, even if the result is unknown.
func (f openAIAPIFallback) send(ctx context.Context, body []byte) (*http.Response, error) {
	prepared, _, err := platformcredits.PrepareResponse(body)
	if err != nil {
		return nil, err
	}
	countBody, err := platformcredits.CountResponseInput(prepared)
	if err != nil {
		return nil, err
	}
	ledger, instance, err := f.authority()
	if err != nil || ledger == nil || instance == "" {
		return nil, errOpenAIAPICreditUnavailable
	}
	preflight, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	for _, account := range f.accounts {
		if preflight.Err() != nil {
			break
		}
		var (
			key     string
			balance platformcredits.Reading
			err     error
		)
		if f.resolveAccount != nil {
			balance, err = f.readBalance(preflight, account.Profile)
			if err != nil || !validFallbackReading(balance, f.now()) {
				continue
			}
			account, key, err = f.resolveAccount(preflight, account)
			if err != nil {
				continue
			}
		} else {
			key, err = f.readKey(account.Profile)
			if err != nil {
				continue
			}
			balance, err = f.readBalance(preflight, account.Profile)
			if err != nil || !validFallbackReading(balance, f.now()) {
				continue
			}
		}
		inputTokens, err := f.countInput(preflight, account, balance.Organization, key, countBody)
		if err != nil {
			continue
		}
		cost, err := platformcredits.QuoteResponse(prepared, inputTokens)
		if err != nil || cost > balance.AvailableMicros || !validFallbackReading(balance, f.now()) {
			continue
		}
		var nonce [10]byte
		rand.Read(nonce[:])
		reservation := resetcoord.APICreditReserveRequest{
			Organisation:    resetcoord.APICreditOrganisation(instance, balance.Organization),
			RequestID:       fmt.Sprintf("%012x%s", f.now().Unix(), hex.EncodeToString(nonce[:])),
			AvailableMicros: balance.AvailableMicros,
			CostMicros:      cost,
			ObservedAt:      balance.ObservedAt.Unix(),
			ExpiresAt:       balance.ExpiresAt.Unix(),
		}
		req, err := publicResponsesRequest(ctx, "/v1/responses", account.ProjectID, balance.Organization, key, prepared)
		if err != nil {
			return nil, errOpenAIAPICreditUnavailable
		}
		reserveCtx, stopReserve := context.WithTimeout(preflight, 3*time.Second)
		err = ledger.ReserveAPICredit(reserveCtx, reservation)
		stopReserve()
		if err != nil {
			continue
		}
		if ctx.Err() != nil || !validFallbackReading(balance, f.now()) {
			return nil, errOpenAIAPICreditUnavailable
		}
		return f.dispatch(ctx, req, prepared, ledger, reservation), nil
	}
	return nil, errOpenAIAPICreditUnavailable
}

func validFallbackReading(reading platformcredits.Reading, now time.Time) bool {
	return platformCreditOrganization.MatchString(reading.Organization) &&
		reading.AvailableMicros > 0 &&
		!reading.ObservedAt.Before(now.Add(-platformCreditReadingAge)) && !reading.ObservedAt.After(now) &&
		reading.ExpiresAt.After(now.Add(openAIAPIFallbackTimeout))
}

func publicResponsesRequest(ctx context.Context, path, project, organisation, key string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, openAIAPIOrigin+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("OpenAI-Organization", organisation)
	req.Header.Set("OpenAI-Project", project)
	return req, nil
}

func (f openAIAPIFallback) countInput(ctx context.Context, account openAIAPIFallbackAccount, organisation, key string, body []byte) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := publicResponsesRequest(ctx, "/v1/responses/input_tokens", account.ProjectID, organisation, key, body)
	if err != nil {
		return 0, err
	}
	resp, err := f.client.Do(req)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil || resp == nil || resp.Body == nil || resp.StatusCode != http.StatusOK {
		return 0, errOpenAIAPICreditUnavailable
	}
	data, err := httputil.ReadBody(resp.Body)
	var count struct {
		Object      string `json:"object"`
		InputTokens int64  `json:"input_tokens"`
	}
	if err != nil || json.Unmarshal(data, &count) != nil || count.Object != "response.input_tokens" || count.InputTokens <= 0 {
		return 0, errOpenAIAPICreditUnavailable
	}
	return count.InputTokens, nil
}

func (f openAIAPIFallback) dispatch(ctx context.Context, req *http.Request, prepared []byte, ledger openAIAPICreditLedger, reservation resetcoord.APICreditReserveRequest) *http.Response {
	resp, err := f.client.Do(req)
	if err != nil || resp == nil || resp.Body == nil || (resp.StatusCode >= 300 && resp.StatusCode < 400) {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return &http.Response{
			StatusCode: http.StatusBadGateway,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(bytes.NewBufferString(`{"error":{"type":"api_error","message":"OpenAI API fallback request did not return a usable response"}}`)),
		}
	}
	contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode == http.StatusOK && (contentType == "application/json" || contentType == "text/event-stream") {
		var request struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(prepared, &request)
		tracked := &openAIAPIFallbackBody{
			source: resp.Body,
			model:  request.Model,
			onUsage: func(input, output int64) {
				cost, err := platformcredits.ResponseCost(prepared, input, output)
				if err != nil || cost > reservation.CostMicros {
					return
				}
				settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				defer cancel()
				_ = ledger.SettleAPICredit(settleCtx, resetcoord.APICreditSettleRequest{
					Organisation: reservation.Organisation,
					RequestID:    reservation.RequestID,
					CostMicros:   cost,
				})
			},
		}
		if contentType == "text/event-stream" {
			tracked.parser = proxy.NewCodexSSEParser(httputil.MaxResponseBody)
		}
		resp.Body = tracked
	}
	return resp
}

type openAIAPIFinalUsage struct {
	Status      string `json:"status"`
	Model       string `json:"model"`
	ServiceTier string `json:"service_tier"`
	Usage       struct {
		InputTokens  *int64 `json:"input_tokens"`
		OutputTokens *int64 `json:"output_tokens"`
	} `json:"usage"`
}

type openAIAPIFallbackBody struct {
	source  io.ReadCloser
	model   string
	onUsage func(input, output int64)

	mu      sync.Mutex
	close   sync.Once
	err     error
	parser  *proxy.CodexSSEParser
	body    []byte
	final   openAIAPIFinalUsage
	invalid bool
}

func (b *openAIAPIFallbackBody) Read(out []byte) (int, error) {
	n, err := b.source.Read(out)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.invalid || (err != nil && err != io.EOF) {
		b.invalid = true
		return n, err
	}
	if b.parser != nil {
		observations, parseErr := b.parser.Feed(out[:n])
		if parseErr != nil {
			b.invalid = true
			return n, err
		}
		for _, observation := range observations {
			switch observation.Kind {
			case proxy.CodexSSEMalformed, proxy.CodexSSEError:
				b.invalid = true
			case proxy.CodexSSECompleted:
				var event struct {
					Response openAIAPIFinalUsage `json:"response"`
				}
				if observation.Type != "response.completed" || b.final.Status != "" || json.Unmarshal(observation.Data, &event) != nil {
					b.invalid = true
				}
				b.final = event.Response
			}
		}
		return n, err
	}
	if n > httputil.MaxResponseBody-len(b.body) {
		b.invalid = true
		return n, err
	}
	b.body = append(b.body, out[:n]...)
	if err == io.EOF {
		b.invalid = json.Unmarshal(b.body, &b.final) != nil
	}
	return n, err
}

func (b *openAIAPIFallbackBody) Close() error {
	b.close.Do(func() {
		b.err = b.source.Close()
		b.mu.Lock()
		final, invalid := b.final, b.invalid
		b.mu.Unlock()
		if !invalid && final.Status == "completed" && final.Model == b.model && final.ServiceTier == "default" &&
			final.Usage.InputTokens != nil && final.Usage.OutputTokens != nil {
			b.onUsage(*final.Usage.InputTokens, *final.Usage.OutputTokens)
		}
	})
	return b.err
}

func loadOpenAIAPIFallback(fsys fsutil.FileSystem, roots userdirs.Roots, version string) func(context.Context, []byte) (*http.Response, error) {
	if _, err := configuredOpenAIAPIFallback(fsys, roots, version, runtime.GOOS); err != nil {
		fmt.Fprintf(os.Stderr, "cq: %v\n", err)
	}
	client := httputil.NewClient(openAIAPIFallbackTimeout, version)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return func(ctx context.Context, body []byte) (*http.Response, error) {
		fallback, err := configuredOpenAIAPIFallback(fsys, roots, version, runtime.GOOS)
		if err != nil || fallback == nil {
			return nil, errOpenAIAPICreditUnavailable
		}
		fallback.client = client
		return fallback.send(ctx, body)
	}
}
