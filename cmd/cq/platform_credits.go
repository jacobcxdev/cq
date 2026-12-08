package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/term"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/platformcredits"
	"github.com/jacobcxdev/cq/internal/userdirs"
	gokeyring "github.com/zalando/go-keyring"
)

const platformCreditProfilePrefix = "profile-"
const platformCreditReadingAge = time.Minute
const platformCreditKeychainService = "cq-platform-billing"

var platformCreditProfileName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)
var platformCreditOrganization = regexp.MustCompile(`^org-[A-Za-z0-9_-]{1,96}$`)

type CodexAPICreditsCmd struct {
	Connect platformCreditConnectCmd `cmd:"" help:"Sign in to Platform in your browser"`
	Read    platformCreditReadCmd    `cmd:"" help:"Read Platform balances headlessly"`
}

type platformCreditConnectCmd struct {
	Profile        string  `arg:"" help:"Local profile name"`
	Organization   string  `arg:"" name:"organisation" help:"OpenAI Platform organisation ID"`
	BrowserDataDir string  `name:"browser-data-dir" help:"Existing Chromium user data directory if CQ cannot find your browser"`
	Browser        string  `help:"Use the legacy isolated sign-in with this Chrome or Edge executable"`
	Clearance      bool    `help:"Read a Cloudflare clearance cookie from the terminal or standard input"`
	ClearanceValue *string `help:"Pass a Cloudflare clearance cookie as an argument (visible in process arguments)"`
}

type platformCreditReadCmd struct {
	Profile string `arg:"" optional:"" help:"Read one profile, or omit to read all"`
}

type platformCreditProfiles struct {
	fs             fsutil.FileSystem
	root           string
	connectSession func(context.Context, string, string, string, string) (platformCreditSession, error)
	connectBrowser func(context.Context, string, string, io.Writer) (platformCreditSession, error)
	findBrowser    func() (string, error)
	readSession    func(context.Context, string, string) (platformcredits.Reading, error)
	rotateGrant    func(context.Context, platformcredits.RefreshGrant) (platformcredits.RefreshGrant, string, error)
	openSession    func(context.Context, string, string) (string, error)
	loadSession    func(string) (string, error)
	storeSession   func(string, string) error
}

type platformCreditAccount struct {
	Organization string `json:"organization"`
	Browser      string `json:"browser,omitempty"`
}

type platformCreditResult struct {
	Profile string                   `json:"profile"`
	Status  string                   `json:"status"`
	Reading *platformcredits.Reading `json:"reading,omitempty"`
	Subject string                   `json:"-"`
}

func newPlatformCreditProfiles(fsys fsutil.FileSystem, state string) platformCreditProfiles {
	return platformCreditProfiles{
		fs:             fsys,
		root:           filepath.Join(state, "platform-credits"),
		connectSession: enrolPlatformCreditSession,
		connectBrowser: enrolExistingPlatformBrowser,
		findBrowser:    platformCreditBrowser,
		readSession:    platformcredits.ReadDashboardSession,
		rotateGrant:    platformcredits.RotatePlatformGrant,
		openSession:    platformcredits.OpenBillingSession,
		loadSession: func(scope string) (string, error) {
			return gokeyring.Get(platformCreditKeychainService, scope)
		},
		storeSession: func(scope, session string) error {
			return gokeyring.Set(platformCreditKeychainService, scope, session)
		},
	}
}

func (p platformCreditProfiles) connect(ctx context.Context, profile, organization, browser, clearance, browserDataDir string, diagnostic io.Writer) (platformCreditResult, error) {
	if !platformCreditProfileName.MatchString(profile) || !platformCreditOrganization.MatchString(organization) {
		return platformCreditResult{}, errors.New("enter a lowercase profile name and a Platform organisation ID beginning with org-")
	}
	fsys := p.fs
	dir := filepath.Join(p.root, platformCreditProfilePrefix+profile)
	if err := fsutil.EnsureSecureDirectory(fsys, dir); err != nil {
		return platformCreditResult{}, err
	}
	lock, err := fsutil.AcquireExclusiveLock(fsys, filepath.Join(dir, "profile.lock"))
	if err != nil {
		return platformCreditResult{}, fmt.Errorf("lock Platform profile: %w", err)
	}
	defer lock.Close()
	path := filepath.Join(dir, "account.json")
	account, err := loadPlatformCreditAccount(fsys, path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return platformCreditResult{}, err
	}
	if err == nil && account.Organization != organization {
		return platformCreditResult{}, errors.New("profile is bound to a different organisation; use a new profile name")
	}
	account.Organization = organization
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	var state platformCreditSession
	if browser == "" && clearance == "" {
		enrolment, lockErr := fsutil.AcquireExclusiveLock(fsys, filepath.Join(p.root, "enrolment.lock"))
		if lockErr != nil {
			return platformCreditResult{}, fmt.Errorf("lock Platform browser enrolment: %w", lockErr)
		}
		defer enrolment.Close()
		state, err = p.connectBrowser(ctx, browserDataDir, account.Organization, diagnostic)
		if err == nil && account.Browser == "" {
			// Older CQ builds require this field even for headless reads.
			account.Browser, _ = p.findBrowser()
		}
	} else {
		if browser != "" {
			account.Browser = browser
		}
		if account.Browser == "" {
			account.Browser, err = p.findBrowser()
			if err != nil {
				return platformCreditResult{}, err
			}
		}
		profileDir := filepath.Join(dir, "browser")
		if err := fsutil.EnsureSecureDirectory(fsys, profileDir); err != nil {
			return platformCreditResult{}, err
		}
		state, err = p.connectSession(ctx, account.Browser, profileDir, account.Organization, clearance)
	}
	if err != nil {
		return platformCreditResult{}, fmt.Errorf("could not verify Platform profile %s: %w", profile, err)
	}
	result := p.collect(ctx, profile, account, state.Billing)
	if result.Reading == nil {
		return platformCreditResult{}, fmt.Errorf("could not verify Platform profile %s (%s)", profile, result.Status)
	}
	data, err := json.Marshal(account)
	if err != nil {
		return platformCreditResult{}, err
	}
	if err := p.saveCreditSession(profile+"/"+account.Organization, state); err != nil {
		return platformCreditResult{}, err
	}
	if err := fsutil.SecureAtomicWrite(fsys, path, data); err != nil {
		return platformCreditResult{}, err
	}
	if state.Grant != nil {
		result.Subject = state.Grant.Subject
	}
	p.storeDisplayObservation(dir, result)
	return result, nil
}

func (p platformCreditProfiles) listProfiles() ([]string, error) {
	if err := fsutil.ValidateSecureDirectory(p.fs, p.root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	entries, err := p.fs.ReadDir(p.root)
	if err != nil {
		return nil, err
	}
	var profiles []string
	for _, entry := range entries {
		if name, ok := strings.CutPrefix(entry.Name(), platformCreditProfilePrefix); ok && entry.IsDir() && platformCreditProfileName.MatchString(name) {
			profiles = append(profiles, name)
		}
	}
	sort.Strings(profiles)
	return profiles, nil
}

func (p platformCreditProfiles) read(ctx context.Context, profile string) ([]platformCreditResult, error) {
	results := []platformCreditResult{}
	var profiles []string
	if profile == "" {
		var err error
		profiles, err = p.listProfiles()
		if err != nil {
			return nil, err
		}
	} else {
		if !platformCreditProfileName.MatchString(profile) {
			return nil, errors.New("invalid Platform profile name")
		}
		if err := fsutil.ValidateSecureDirectory(p.fs, p.root); err != nil {
			return nil, err
		}
		profiles = append(profiles, profile)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type profileRead struct {
		result platformCreditResult
		err    error
	}
	reads := make([]profileRead, len(profiles))
	var wait sync.WaitGroup
	for index, name := range profiles {
		wait.Go(func() {
			defer func() {
				if recover() != nil {
					reads[index].err = errors.New("Platform profile read panic")
				}
			}()
			reads[index].result, reads[index].err = p.readProfileWithDisplay(ctx, name, true)
		})
	}
	wait.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for index, name := range profiles {
		result, err := reads[index].result, reads[index].err
		if errors.Is(err, os.ErrNotExist) && profile == "" {
			continue // a profile whose sign-in never completed
		}
		if err != nil {
			if profile != "" {
				return nil, fmt.Errorf("read Platform profile %s: %w", name, err)
			}
			result = platformCreditResult{Profile: name, Status: "unavailable"}
		}
		results = append(results, result)
	}
	return results, nil
}

func (p platformCreditProfiles) readProfile(ctx context.Context, profile string) (platformCreditResult, error) {
	return p.readProfileWithDisplay(ctx, profile, false)
}

func (p platformCreditProfiles) readProfileWithDisplay(ctx context.Context, profile string, recordDisplay bool) (observed platformCreditResult, readErr error) {
	fsys := p.fs
	dir := filepath.Join(p.root, platformCreditProfilePrefix+profile)
	if err := fsutil.ValidateSecureDirectory(fsys, dir); err != nil {
		return platformCreditResult{}, err
	}
	lock, err := fsutil.AcquireExclusiveLock(fsys, filepath.Join(dir, "profile.lock"))
	if err != nil {
		return platformCreditResult{}, err
	}
	defer lock.Close()
	account, err := loadPlatformCreditAccount(fsys, filepath.Join(dir, "account.json"))
	if err != nil {
		return platformCreditResult{}, err
	}
	if recordDisplay {
		defer func() {
			if readErr == nil {
				p.storeDisplayObservation(dir, observed)
			}
		}()
	}
	if err := ctx.Err(); err != nil {
		return platformCreditResult{}, err
	}
	scope := profile + "/" + account.Organization
	session, err := p.loadSession(scope)
	if errors.Is(err, gokeyring.ErrNotFound) {
		return platformCreditResult{Profile: profile, Status: "sign_in_required"}, nil
	}
	if err != nil {
		return platformCreditResult{}, errors.New("could not read Platform billing session from the system credential store")
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	state, err := decodePlatformCreditSession(session)
	if err != nil {
		return platformCreditResult{}, err
	}
	result := p.collect(ctx, profile, account, state.Billing)
	if state.Grant != nil {
		result.Subject = state.Grant.Subject
	}
	if result.Status != "sign_in_required" || state.Grant == nil || state.RefreshPending {
		return result, nil
	}
	if time.Now().Before(state.RetryAfter) {
		return platformCreditResult{Profile: profile, Status: "unavailable"}, nil
	}
	renewed, err := p.renewCreditSession(ctx, profile, account, scope, state)
	renewed.Subject = result.Subject
	return renewed, err
}

func (p platformCreditProfiles) collect(ctx context.Context, profile string, account platformCreditAccount, session string) platformCreditResult {
	result := platformCreditResult{Profile: profile, Status: "unavailable"}
	reading, err := p.readSession(ctx, account.Organization, session)
	now := time.Now()
	switch {
	case errors.Is(err, platformcredits.ErrLoginRequired):
		result.Status = "sign_in_required"
	case errors.Is(err, platformcredits.ErrWrongOrganization):
		result.Status = "wrong_organisation"
	case errors.Is(err, platformcredits.ErrBrowserVerificationRequired):
		result.Status = "browser_verification_required"
	case err != nil:
	case reading.Organization != account.Organization:
		result.Status = "wrong_organisation"
	case !platformCreditReadingFresh(reading, now):
		result.Status = "stale"
	default:
		result.Status = "available"
		result.Reading = &reading
	}
	return result
}

func platformCreditReadingFresh(reading platformcredits.Reading, now time.Time) bool {
	return !reading.ObservedAt.Before(now.Add(-platformCreditReadingAge)) && !reading.ObservedAt.After(now) &&
		(reading.ExpiresAt.IsZero() || reading.ExpiresAt.After(now))
}

func loadPlatformCreditAccount(fsys fsutil.FileSystem, path string) (platformCreditAccount, error) {
	var account platformCreditAccount
	data, err := fsutil.ReadSecureFile(fsys, path, 4096)
	if err != nil {
		return account, err
	}
	if json.Unmarshal(data, &account) != nil || !platformCreditOrganization.MatchString(account.Organization) || (account.Browser != "" && !filepath.IsAbs(account.Browser)) {
		return platformCreditAccount{}, errors.New("invalid Platform profile settings")
	}
	return account, nil
}

func platformCreditBrowser() (string, error) {
	var candidates []string
	switch runtime.GOOS {
	case "darwin":
		candidates = []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge", "/Applications/Dia.app/Contents/MacOS/Dia"}
	case "windows":
		for _, variable := range []string{"ProgramFiles", "ProgramFiles(x86)", "LOCALAPPDATA"} {
			if root := os.Getenv(variable); filepath.IsAbs(root) {
				candidates = append(candidates, filepath.Join(root, "Google", "Chrome", "Application", "chrome.exe"),
					filepath.Join(root, "Microsoft", "Edge", "Application", "msedge.exe"))
			}
		}
	default:
		candidates = []string{"google-chrome", "chromium", "chromium-browser", "microsoft-edge"}
	}
	for _, candidate := range candidates {
		if path, err := exec.LookPath(candidate); err == nil {
			return filepath.Abs(path)
		}
	}
	return "", errors.New("Chrome or Edge was not found; specify its executable with --browser")
}

func runPlatformCredits(ctx context.Context, opts CodexAPICreditsCmd, connect, jsonOutput bool, out, diagnostic io.Writer) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	roots, err := userdirs.Default()
	if err != nil {
		return err
	}
	runner := newPlatformCreditProfiles(fsutil.OSFileSystem{}, roots.State)
	if connect {
		if opts.Connect.BrowserDataDir != "" {
			if !filepath.IsAbs(opts.Connect.BrowserDataDir) {
				return errors.New("provide an absolute path for --browser-data-dir")
			}
			if opts.Connect.Browser != "" || opts.Connect.Clearance || opts.Connect.ClearanceValue != nil {
				return errors.New("--browser-data-dir applies only to the existing-browser sign-in")
			}
		}
		clearance := ""
		if opts.Connect.ClearanceValue != nil {
			if opts.Connect.Clearance {
				return errors.New("choose either --clearance or --clearance-value")
			}
			clearance, err = parsePlatformCreditClearance([]byte(*opts.Connect.ClearanceValue))
			if err != nil {
				return err
			}
		} else if opts.Connect.Clearance {
			value, err := readPlatformCreditClearance(os.Stdin, diagnostic)
			if err != nil {
				return err
			}
			clearance = value
		}
		browser := opts.Connect.Browser
		if browser != "" {
			if !filepath.IsAbs(browser) {
				return errors.New("provide an absolute path for --browser")
			}
			if _, err := exec.LookPath(browser); err != nil {
				return errors.New("the specified browser executable is unavailable")
			}
		}
		legacy := browser != "" || clearance != ""
		if legacy {
			fmt.Fprintln(diagnostic, "Sign in to OpenAI Platform and select the specified organisation in Billing Overview.")
		}
		result, err := runner.connect(ctx, opts.Connect.Profile, opts.Connect.Organization, browser, clearance, opts.Connect.BrowserDataDir, diagnostic)
		if err != nil {
			if legacy && errors.Is(err, platformcredits.ErrBrowserVerificationRequired) {
				if clearance != "" {
					return errors.New("OpenAI Platform rejected the imported browser clearance; copy a fresh cf_clearance value from this device and retry")
				}
				return errors.New("OpenAI Platform browser verification did not complete; retry with --clearance and paste the cf_clearance value from this device")
			}
			return err
		}
		return writePlatformCredits(out, []platformCreditResult{result}, jsonOutput)
	}
	results, err := runner.read(ctx, opts.Read.Profile)
	if err != nil {
		return err
	}
	return writePlatformCredits(out, results, jsonOutput)
}

func readPlatformCreditClearance(input io.Reader, diagnostic io.Writer) (string, error) {
	var raw []byte
	var err error
	if file, ok := input.(*os.File); ok && term.IsTerminal(file.Fd()) {
		fmt.Fprint(diagnostic, "Cloudflare clearance cookie: ")
		raw, err = term.ReadPassword(file.Fd())
		fmt.Fprintln(diagnostic)
	} else {
		raw, err = bufio.NewReaderSize(input, 4097).ReadSlice('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
	}
	if err != nil {
		clear(raw)
		return "", errors.New("could not read Cloudflare clearance cookie")
	}
	value, parseErr := parsePlatformCreditClearance(raw)
	clear(raw)
	return value, parseErr
}

func parsePlatformCreditClearance(raw []byte) (string, error) {
	value := strings.TrimSpace(string(raw))
	value = strings.TrimPrefix(value, "cf_clearance=")
	if len(value) == 0 || len(value) > 4096 {
		return "", errors.New("invalid Cloudflare clearance cookie")
	}
	for index := range len(value) {
		if value[index] <= ' ' || value[index] >= 0x7f || value[index] == ';' {
			return "", errors.New("invalid Cloudflare clearance cookie")
		}
	}
	return value, nil
}

func writePlatformCredits(out io.Writer, results []platformCreditResult, jsonOutput bool) error {
	if jsonOutput {
		return json.NewEncoder(out).Encode(results)
	}
	if len(results) == 0 {
		_, err := fmt.Fprintln(out, "No OpenAI Platform profiles connected.")
		return err
	}
	for _, result := range results {
		if result.Reading == nil {
			if _, err := fmt.Fprintf(out, "%s  %s\n", result.Profile, strings.ReplaceAll(result.Status, "_", " ")); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(out, "%s  %s  $%.2f\n", result.Profile, result.Reading.Organization, float64(result.Reading.AvailableMicros)/1_000_000); err != nil {
			return err
		}
	}
	return nil
}
