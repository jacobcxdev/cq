package zcode

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/httputil"
)

// ClientVersion is the bundled stable release used before discovery succeeds.
const ClientVersion = "4.2.1"
const releasePage = "https://zcode.z.ai/en"

var releases versionCache

// EnableVersionDiscovery configures the CLI before starting workers. Discovery
// uses a separate public client, never an account's authenticated transport.
func EnableVersionDiscovery() {
	releases.mu.Lock()
	defer releases.mu.Unlock()
	releases.client = &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type versionCache struct {
	mu      sync.Mutex
	client  httputil.Doer
	current string
	next    time.Time
}

// CurrentVersion returns the latest stable release known to this process.
func CurrentVersion(ctx context.Context) string {
	return releases.resolve(ctx, time.Now())
}

func versionFor(ctx context.Context, configured string) string {
	if configured != ClientVersion {
		return configured
	}
	return CurrentVersion(ctx)
}

func (v *versionCache) resolve(ctx context.Context, now time.Time) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.current == "" {
		v.current = ClientVersion
	}
	if v.client == nil || now.Before(v.next) || ctx.Err() != nil {
		return v.current
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releasePage, nil)
	if err != nil {
		return v.current
	}
	latest := publishedVersion(v.client, req)
	if ctx.Err() != nil {
		return v.current
	}
	if latest == "" {
		v.next = now.Add(time.Minute)
		return v.current
	}
	if newer(latest, v.current) {
		v.current = latest
	}
	v.next = now.Add(5 * time.Minute)
	return v.current
}

// Accept stable installer links on the official download page. Both the
// release directory and the installer name must identify the same version.
var installerLink = regexp.MustCompile(`href="https://cdn-zcode\.z\.ai/zcode/electron/releases/([0-9]+\.[0-9]+\.[0-9]+)/(?:macos|windows|linux)-(?:arm64|x64)/ZCode-([0-9]+\.[0-9]+\.[0-9]+)-(?:mac|win|linux)-(?:arm64|x64)\.(?:dmg|exe|deb|rpm|AppImage)"`)

func publishedVersion(client httputil.Doer, req *http.Request) string {
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := httputil.ReadBody(resp.Body)
	if err != nil {
		return ""
	}
	best := "0.0.0"
	for _, m := range installerLink.FindAllSubmatch(body, -1) {
		candidate := string(m[1])
		if candidate == string(m[2]) && newer(candidate, best) {
			best = candidate
		}
	}
	if best == "0.0.0" {
		return ""
	}
	return best
}

func newer(a, b string) bool {
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	greater, decided := false, false
	for i, s := range left {
		x, err := strconv.ParseUint(s, 10, 32)
		if err != nil || strconv.FormatUint(x, 10) != s {
			return false
		}
		y, _ := strconv.ParseUint(right[i], 10, 32)
		if !decided && x != y {
			greater, decided = x > y, true
		}
	}
	return greater
}
