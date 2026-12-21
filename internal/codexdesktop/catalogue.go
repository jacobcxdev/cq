package codexdesktop

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/dots"
	"github.com/jacobcxdev/cq/internal/httputil"
)

const NativeUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/155.0.0.0 Safari/537.36"

const catalogueRequestTimeout = 20 * time.Second

// CatalogueClient reads owner credentials and native profiles without refreshing them.
type CatalogueClient struct {
	Settings *Settings
	HTTP     httputil.Doer
	Origin   string
	Now      func() time.Time
}

func (c *CatalogueClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

type CatalogueHTTPError = dots.CatalogueHTTPError
type DiscoveredDot = dots.DiscoveredDot
type Discovery = dots.Discovery
type RootOwner = dots.RootOwner

type Catalogue struct {
	UnavailableProfiles  []string
	unavailableResources map[string][]string
	System               Account
	Profiles             []map[string]any
	Owners               map[string]Account
	Summary              []map[string]any
}

type CatalogueFixture = Catalogue

// Get substitutes only the selected owner's identity and bounds every response.
func (c *CatalogueClient) Get(ctx context.Context, account Account, path string, headers http.Header) (map[string]any, error) {
	origin := c.Origin
	if origin == "" {
		origin = "https://chatgpt.com"
	}
	base, err := url.Parse(origin)
	if err != nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || (base.Scheme != "https" && base.Scheme != "http") || base.Path != "" && base.Path != "/" {
		return nil, fmt.Errorf("invalid catalogue origin")
	}
	relative, err := url.Parse(path)
	if err != nil || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || relative.IsAbs() || relative.Host != "" || relative.Fragment != "" {
		return nil, fmt.Errorf("invalid catalogue path")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base.ResolveReference(relative).String(), nil)
	if err != nil {
		return nil, fmt.Errorf("invalid catalogue request")
	}
	for key, values := range headers {
		switch strings.ToLower(key) {
		case "authorization", "chatgpt-account-id", "x-openai-account-routing-override", "x-openai-expected-account-id", "cookie", "x-openai-orbit-selection", "host", "content-length", "connection":
			continue
		}
		request.Header[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
	}
	if request.Header.Get("User-Agent") == "" {
		request.Header.Set("User-Agent", NativeUserAgent)
	}
	request.Header.Set("Authorization", "Bearer "+account.Token)
	request.Header.Set("ChatGPT-Account-Id", account.AccountID)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Accept-Encoding", "identity")
	client := c.HTTP
	if client == nil {
		bounded := probeHTTPClient()
		bounded.Timeout = catalogueRequestTimeout
		client = bounded
	}
	response, err := client.Do(request)
	if err != nil {
		// Transport errors can contain URLs or headers; do not expose credential-bearing details.
		return nil, fmt.Errorf("catalog request failed")
	}
	if response == nil || response.Body == nil {
		return nil, fmt.Errorf("catalog response unavailable")
	}
	defer response.Body.Close()
	body, err := httputil.ReadBody(response.Body)
	if err != nil {
		return nil, fmt.Errorf("catalog response unavailable: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		return nil, &CatalogueHTTPError{Status: response.StatusCode}
	}
	var value map[string]any
	if json.Unmarshal(body, &value) != nil || value == nil {
		return nil, fmt.Errorf("invalid catalog response")
	}
	return value, nil
}

// Discover returns safe availability outcomes while preserving ownership collisions as errors.
func (c *CatalogueClient) Discover(ctx context.Context) (Discovery, error) {
	inventory, err := c.Inventory()
	if err != nil {
		return Discovery{}, err
	}
	return c.discoverInventory(ctx, inventory)
}

func (c *CatalogueClient) discoverInventory(ctx context.Context, inventory Inventory) (Discovery, error) {
	return dots.Discover(inventory, func(account Account) (map[string]any, error) {
		return c.Get(ctx, account, "/backend-api/tbo/primary", nil)
	})
}

func (c *CatalogueClient) Catalogue(ctx context.Context, account Account, headers http.Header) ([]map[string]any, error) {
	items := []map[string]any{}
	cursor, seen := "", map[string]bool{}
	for page := 0; page < 20; page++ {
		query := url.Values{"limit": {"25"}, "include_room_preview": {"false"}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		value, err := c.Get(ctx, account, "/backend-api/tbo?"+query.Encode(), headers)
		if err != nil {
			return nil, err
		}
		rows, ok := value["items"].([]any)
		if !ok {
			return nil, fmt.Errorf("invalid catalog items")
		}
		for _, row := range rows {
			item, ok := row.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("invalid catalog item")
			}
			items = append(items, item)
		}
		if value["cursor"] == nil {
			return items, nil
		}
		cursor, ok = value["cursor"].(string)
		if !ok || cursor == "" {
			return nil, fmt.Errorf("invalid catalog cursor")
		}
		if seen[cursor] {
			return nil, fmt.Errorf("catalog cursor repeated")
		}
		seen[cursor] = true
	}
	return nil, fmt.Errorf("catalog pagination exceeds proof scope")
}

func (c *CatalogueClient) PrimaryRoots(ctx context.Context, accounts map[string]Account, headers http.Header) (map[string]RootOwner, error) {
	if c.Settings == nil {
		return nil, fmt.Errorf("Dots settings unavailable")
	}
	return dots.PrimaryRoots(c.Settings.ProfileIDs(), accounts, func(account Account) (map[string]any, error) {
		return c.Get(ctx, account, "/backend-api/tbo/primary", headers)
	})
}

func (c *CatalogueClient) Fixture(ctx context.Context, headers http.Header, primaryItems []map[string]any) (*Catalogue, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	inventory, err := c.Inventory()
	if err != nil {
		return nil, err
	}
	profiles := c.Settings.ProfileIDs()
	// Fetch independent owners concurrently inside the caller's shared deadline.
	// Assemble afterwards in inventory order so completion timing cannot reorder
	// the sidebar or bypass resource collision checks.
	results := make([]dots.OwnerCatalogue, len(inventory.Accounts))
	slots := make(chan struct{}, 8)
	var pending sync.WaitGroup
	for index, account := range inventory.Accounts {
		results[index].Account = account
		if _, configured := profiles[account.Alias]; !configured {
			continue
		}
		if account.AccountID == inventory.System.AccountID {
			results[index].Items = primaryItems
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		pending.Add(1)
		go func(index int, account Account) {
			defer pending.Done()
			defer func() { <-slots }()
			defer func() {
				if recover() != nil {
					results[index].Err = fmt.Errorf("catalogue owner worker panic")
				}
			}()
			results[index].Items, results[index].Err = c.Catalogue(ctx, account, headers)
		}(index, account)
	}
	pending.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	selected, err := dots.SelectCatalogue(inventory.System, profiles, results, c.Settings.IntegrationMode == "native")
	if err != nil {
		return nil, err
	}
	return &Catalogue{
		System: selected.System, Profiles: selected.Profiles, Owners: selected.Owners,
		Summary: selected.Summary, UnavailableProfiles: selected.UnavailableProfiles,
	}, nil
}
