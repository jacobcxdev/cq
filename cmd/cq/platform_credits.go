package main

import (
	"bufio"
	"bytes"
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
	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/platformcredits"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/userdirs"
	gokeyring "github.com/zalando/go-keyring"
)

const platformCreditProfilePrefix = "profile-"
const platformCreditReadingAge = time.Minute
const platformCreditKeychainService = "cq-platform-billing"
const platformCreditAPIKeyService = "cq-platform-api-key"

var platformCreditProfileName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)
var platformCreditOrganization = regexp.MustCompile(`^org-[A-Za-z0-9_-]{1,96}$`)

type CodexAPICreditsCmd struct {
	Connect    platformCreditConnectCmd    `cmd:"" help:"Sign in to Platform and connect API credits"`
	Disconnect platformCreditDisconnectCmd `cmd:"" help:"Disconnect saved Platform API credits"`
	Read       platformCreditReadCmd       `cmd:"" help:"Read Platform balances headlessly"`
}

type platformCreditConnectCmd struct {
	Profile        string  `arg:"" optional:"" help:"Optional local profile name (or Platform organisation ID)"`
	Organization   string  `arg:"" name:"organisation" optional:"" help:"Optional OpenAI Platform organisation ID"`
	ProjectID      string  `name:"project-id" help:"Optional OpenAI Platform project ID for API fallback"`
	ServiceAccount bool    `name:"service-account" help:"Create a project service account using a one-time interactive admin key"`
	APIKey         bool    `name:"api-key" help:"Add or replace the project key for API fallback"`
	NoFallback     bool    `name:"no-fallback" help:"Connect billing balance reads without enabling API credit fallback"`
	BrowserDataDir string  `name:"browser-data-dir" help:"Existing Chromium user data directory if CQ cannot find your browser"`
	Browser        string  `help:"Use the legacy isolated sign-in with this Chrome or Edge executable"`
	Clearance      bool    `help:"Read a Cloudflare clearance cookie from the terminal or standard input"`
	ClearanceValue *string `help:"Pass a Cloudflare clearance cookie as an argument (visible in process arguments)"`
}

type platformCreditDisconnectCmd struct {
	Profile string `arg:"" optional:"" help:"Profile name, email, or organisation ID to disconnect"`
	All     bool   `help:"Disconnect all saved Platform profiles"`
}

type platformCreditReadCmd struct {
	Profile string `arg:"" optional:"" help:"Read one profile, or omit to read all"`
}

type platformCreditConnectOptions struct {
	Profile        string
	Organization   string
	ProjectID      string
	ManualAPIKey   bool
	ServiceAccount bool
	NoFallback     bool
	Browser        string
	Clearance      string
	BrowserDataDir string
}

type platformCreditProfiles struct {
	fs                   fsutil.FileSystem
	root                 string
	connectSession       func(context.Context, string, string, string, string) (platformCreditSession, error)
	connectBrowser       func(context.Context, string, string, io.Writer) (platformCreditSession, error)
	findBrowser          func() (string, error)
	readSession          func(context.Context, string, string) (platformcredits.Reading, error)
	rotateGrant          func(context.Context, platformcredits.RefreshGrant) (platformcredits.RefreshGrant, string, error)
	openSession          func(context.Context, string, string) (string, error)
	loadSession          func(string) (string, error)
	storeSession         func(string, string) error
	deleteSession        func(string) error
	loadAPIKey           func(string) (string, error)
	storeAPIKey          func(string, string) error
	deleteAPIKey         func(string) error
	provisionKey         func(context.Context, string, string, io.Reader, io.Writer) (string, error)
	promptAPIKey         func(string, io.Reader, io.Writer) (string, string, error)
	codexEmailForSubject func(context.Context, string) string
}

type platformCreditAccount struct {
	Subject          string `json:"subject,omitempty"`
	FallbackDisabled bool   `json:"fallback_disabled,omitempty"`
	Organization     string `json:"organization"`
	ProjectID        string `json:"project_id,omitempty"`
	Email            string `json:"email,omitempty"`
	Browser          string `json:"browser,omitempty"`
}

type platformCreditResult struct {
	FallbackDisabled bool                     `json:"fallback_disabled,omitempty"`
	Profile          string                   `json:"profile"`
	Status           string                   `json:"status"`
	Reading          *platformcredits.Reading `json:"reading,omitempty"`
	ProjectID        string                   `json:"project_id,omitempty"`
	FallbackEnabled  bool                     `json:"fallback_enabled"`
	Subject          string                   `json:"-"`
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
		deleteSession: func(scope string) error {
			return gokeyring.Delete(platformCreditKeychainService, scope)
		},
		loadAPIKey: func(scope string) (string, error) {
			return gokeyring.Get(platformCreditAPIKeyService, scope)
		},
		storeAPIKey: func(scope, key string) error {
			return gokeyring.Set(platformCreditAPIKeyService, scope, key)
		},
		deleteAPIKey: func(scope string) error {
			return gokeyring.Delete(platformCreditAPIKeyService, scope)
		},
		promptAPIKey: promptPlatformAPIKey,
		provisionKey: provisionPlatformServiceAccount,
		codexEmailForSubject: func(ctx context.Context, subject string) string {
			if subject == "" {
				return ""
			}
			accounts, err := codexprov.New(httputil.NewClient(5*time.Second, version)).RoutingAccounts(ctx)
			if err != nil {
				return ""
			}
			for _, acct := range accounts {
				if acct.Subject == subject && strings.TrimSpace(acct.Email) != "" {
					return strings.TrimSpace(acct.Email)
				}
			}
			return ""
		},
	}
}

func resolvePlatformConnectArgs(profileArg, orgArg string) (string, string, error) {
	profile := strings.TrimSpace(profileArg)
	org := strings.TrimSpace(orgArg)
	if profile != "" && org == "" && strings.HasPrefix(profile, "org-") {
		org = profile
		profile = ""
	}
	if profile != "" && !platformCreditProfileName.MatchString(profile) {
		return "", "", errors.New("enter a lowercase profile name and an optional Platform organisation ID beginning with org-")
	}
	if org != "" && !platformCreditOrganization.MatchString(org) {
		return "", "", errors.New("enter a lowercase profile name and a Platform organisation ID beginning with org-")
	}
	return profile, org, nil
}

func (p platformCreditProfiles) connect(ctx context.Context, profile, organization, browser, clearance, browserDataDir string, diagnostic io.Writer) (platformCreditResult, error) {
	return p.connectWithOptions(ctx, platformCreditConnectOptions{
		Profile:        profile,
		Organization:   organization,
		Browser:        browser,
		Clearance:      clearance,
		BrowserDataDir: browserDataDir,
	}, nil, diagnostic)
}

func (p platformCreditProfiles) connectWithOptions(ctx context.Context, opts platformCreditConnectOptions, input io.Reader, diagnostic io.Writer) (platformCreditResult, error) {
	profile, organization, err := resolvePlatformConnectArgs(opts.Profile, opts.Organization)
	if err != nil {
		return platformCreditResult{}, err
	}
	if opts.ProjectID != "" && !openAIAPIProjectID.MatchString(opts.ProjectID) {
		return platformCreditResult{}, errors.New("enter a Platform project ID beginning with proj_")
	}
	fsys := p.fs
	if err := fsutil.EnsureSecureDirectory(fsys, p.root); err != nil {
		return platformCreditResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	// If a profile was named upfront, verify it is not already bound to a different org.
	if profile != "" && organization != "" {
		existingDir := filepath.Join(p.root, platformCreditProfilePrefix+profile)
		if existing, loadErr := loadPlatformCreditAccount(fsys, filepath.Join(existingDir, "account.json")); loadErr == nil && existing.Organization != organization {
			return platformCreditResult{}, errors.New("profile is bound to a different organisation; use a new profile name")
		}
	}

	var state platformCreditSession
	var legacyBrowser string
	if opts.Browser == "" && opts.Clearance == "" {
		enrolment, lockErr := fsutil.AcquireExclusiveLock(fsys, filepath.Join(p.root, "enrolment.lock"))
		if lockErr != nil {
			return platformCreditResult{}, fmt.Errorf("lock Platform browser enrolment: %w", lockErr)
		}
		state, err = p.connectBrowser(ctx, opts.BrowserDataDir, organization, diagnostic)
		enrolment.Close()
		if err == nil && p.findBrowser != nil {
			// Older CQ builds require this field even for headless reads.
			legacyBrowser, _ = p.findBrowser()
		}
	} else {
		legacyBrowser = opts.Browser
		if legacyBrowser == "" {
			if p.findBrowser == nil {
				return platformCreditResult{}, errors.New("Chrome or Edge was not found; specify its executable with --browser")
			}
			legacyBrowser, err = p.findBrowser()
			if err != nil {
				return platformCreditResult{}, err
			}
		}
		stagingDir := filepath.Join(p.root, "enrol-browser")
		if profile != "" {
			stagingDir = filepath.Join(p.root, platformCreditProfilePrefix+profile, "browser")
		}
		if err := fsutil.EnsureSecureDirectory(fsys, stagingDir); err != nil {
			return platformCreditResult{}, err
		}
		state, err = p.connectSession(ctx, legacyBrowser, stagingDir, organization, opts.Clearance)
	}
	if err != nil {
		label := profile
		if label == "" {
			label = organization
		}
		if label == "" {
			return platformCreditResult{}, fmt.Errorf("could not verify Platform account: %w", err)
		}
		return platformCreditResult{}, fmt.Errorf("could not verify Platform profile %s: %w", label, err)
	}

	if organization == "" {
		organization = state.discoveredOrg
	}
	if !platformCreditOrganization.MatchString(organization) {
		return platformCreditResult{}, errors.New("could not determine OpenAI Platform organisation ID from sign-in")
	}

	var matchedEmail string
	if state.Grant != nil && state.Grant.Subject != "" && p.codexEmailForSubject != nil {
		matchedEmail = p.codexEmailForSubject(ctx, state.Grant.Subject)
	}
	if matchedEmail == "" {
		matchedEmail = state.discoveredEmail
	}
	if profile == "" {
		profile = p.deriveProfileName(organization, matchedEmail)
	}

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
	var subject string
	if state.Grant != nil {
		subject = state.Grant.Subject
	}
	if (account.Subject != "" && account.Subject != subject) ||
		(account.Subject == "" && account.Email != "" && matchedEmail != "" && !strings.EqualFold(account.Email, matchedEmail)) {
		return platformCreditResult{}, errors.New("profile belongs to a different Platform login; choose a different profile")
	}
	account.Subject = subject
	account.Organization = organization
	if matchedEmail != "" {
		account.Email = matchedEmail
	}
	if account.Browser == "" && legacyBrowser != "" {
		account.Browser = legacyBrowser
	}

	result := p.collect(ctx, profile, account, state.Billing)
	if result.Reading == nil {
		return platformCreditResult{}, fmt.Errorf("could not verify Platform profile %s (%s)", profile, result.Status)
	}

	scope := profile + "/" + account.Organization
	if err := p.saveCreditSession(scope, state); err != nil {
		return platformCreditResult{}, err
	}

	// Billing authorisation alone cannot grant API spending access.
	var setupErr error
	if !opts.NoFallback {
		setupErr = p.configureFallbackAPIKey(ctx, scope, &account, state, opts, input, diagnostic)
	}

	if setupErr == nil {
		account.FallbackDisabled = opts.NoFallback
	}
	data, err := json.Marshal(account)
	if err != nil {
		return platformCreditResult{}, err
	}
	if err := fsutil.SecureAtomicWrite(fsys, path, data); err != nil {
		return platformCreditResult{}, err
	}
	if state.Grant != nil {
		result.Subject = state.Grant.Subject
	}
	result.ProjectID = account.ProjectID
	result.FallbackDisabled = account.FallbackDisabled
	result.FallbackEnabled = !account.FallbackDisabled && account.ProjectID != "" && p.hasStoredAPIKey(scope)
	p.storeDisplayObservation(dir, result)
	return result, setupErr
}

func (p platformCreditProfiles) hasStoredAPIKey(scope string) bool {
	if p.loadAPIKey == nil {
		return false
	}
	key, err := p.loadAPIKey(scope)
	return err == nil && openAIAPIProjectKey.MatchString(strings.TrimSpace(key))
}

func (p platformCreditProfiles) configureFallbackAPIKey(ctx context.Context, scope string, account *platformCreditAccount, state platformCreditSession, opts platformCreditConnectOptions, input io.Reader, diagnostic io.Writer) error {
	if p.storeAPIKey == nil {
		return nil
	}
	if !opts.ManualAPIKey && account.ProjectID != "" && (opts.ProjectID == "" || opts.ProjectID == account.ProjectID) && p.hasStoredAPIKey(scope) {
		return nil
	}
	project := opts.ProjectID
	if project == "" {
		project = account.ProjectID
	}
	if project == "" {
		for _, candidate := range state.discoveredProjects {
			if candidate.IsDefault || len(state.discoveredProjects) == 1 {
				project = candidate.ID
				break
			}
		}
	}
	var key string
	var err error
	if !opts.ServiceAccount {
		if p.promptAPIKey == nil || input == nil {
			return nil
		}
		project, key, err = p.promptAPIKey(project, input, diagnostic)
		if err != nil {
			return err
		}
		opts.ServiceAccount = !opts.ManualAPIKey && key == "create"
	}
	if opts.ServiceAccount {
		if account.ProjectID != "" || p.loadAPIKey == nil || p.provisionKey == nil {
			return errors.New("check the existing fallback key before creating a service account")
		}
		if _, lookupErr := p.loadAPIKey(scope); !errors.Is(lookupErr, gokeyring.ErrNotFound) {
			return errors.New("could not confirm an empty fallback key slot; check the system credential store")
		}
		verified := false
		for _, candidate := range state.discoveredProjects {
			if candidate.ID == project && openAIAPIProjectID.MatchString(project) {
				verified = true
				break
			}
		}
		if !verified || state.discoveredOrg != account.Organization {
			return errors.New("choose an active project from the connected organisation with --project-id")
		}
		key, err = p.provisionKey(ctx, account.Organization, project, input, diagnostic)
	}
	if err != nil {
		return err
	}
	if key == "" && !opts.ServiceAccount && !opts.ManualAPIKey {
		return nil
	}
	if !openAIAPIProjectID.MatchString(project) || !openAIAPIProjectKey.MatchString(key) {
		return errors.New("API fallback key not saved: enter a project ID starting with proj_ and a project key starting with sk-proj- or sk-svcacct-")
	}
	if err := p.storeAPIKey(scope, key); err != nil {
		if opts.ServiceAccount {
			return errors.New("service account created but key storage failed; revoke the new service account in Platform")
		}
		return errors.New("could not store OpenAI API fallback key in the system credential store")
	}
	account.ProjectID = project
	return nil
}

func provisionPlatformServiceAccount(ctx context.Context, org, project string, input io.Reader, diagnostic io.Writer) (string, error) {
	f, ok := input.(*os.File)
	if !ok || f == nil || !term.IsTerminal(f.Fd()) || diagnostic == nil {
		return "", errors.New("--service-account requires an interactive terminal")
	}
	fmt.Fprintf(diagnostic, "Create cq-api-fallback in %s / %s. Organisation admin key (hidden, never saved): ", org, project)
	admin, err := term.ReadPassword(f.Fd())
	defer clear(admin)
	fmt.Fprintln(diagnostic)
	if err != nil {
		return "", errors.New("could not read organisation admin key")
	}
	return platformcredits.ProvisionProjectAPIKey(ctx, org, project, bytes.TrimSpace(admin))
}

func (p platformCreditProfiles) deriveProfileName(organisation, email string) string {
	if profiles, err := p.listProfiles(); err == nil {
		for _, name := range profiles {
			acct, loadErr := loadPlatformCreditAccount(p.fs, filepath.Join(p.root, platformCreditProfilePrefix+name, "account.json"))
			if loadErr == nil && acct.Organization == organisation {
				return name
			}
		}
	}
	if slug := sanitisePlatformProfileSlug(email); slug != "" {
		if !p.profileBoundToOtherOrg(slug, organisation) {
			return slug
		}
	}
	if slug := sanitisePlatformProfileSlug(organisation); slug != "" {
		return slug
	}
	return "default"
}

func (p platformCreditProfiles) profileBoundToOtherOrg(profile, organisation string) bool {
	acct, err := loadPlatformCreditAccount(p.fs, filepath.Join(p.root, platformCreditProfilePrefix+profile, "account.json"))
	return err == nil && acct.Organization != organisation
}

func sanitisePlatformProfileSlug(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	var b strings.Builder
	lastDash := false
	for _, r := range raw {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		case r == '_' || r == '-' || r == '.' || r == '@' || r == '+':
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
		if b.Len() >= 48 {
			break
		}
	}
	slug := strings.TrimRight(b.String(), "-_")
	if !platformCreditProfileName.MatchString(slug) {
		return ""
	}
	return slug
}

func (p platformCreditProfiles) disconnect(ctx context.Context, target string, all bool) ([]string, error) {
	profiles, err := p.listProfiles()
	if err != nil {
		return nil, err
	}
	if len(profiles) == 0 {
		return nil, nil
	}
	var chosen []string
	switch {
	case all:
		chosen = profiles
	case strings.TrimSpace(target) == "":
		if len(profiles) == 1 {
			chosen = profiles
		} else {
			return nil, fmt.Errorf("multiple Platform profiles are connected (%s); specify a profile or pass --all", strings.Join(profiles, ", "))
		}
	default:
		match, matchErr := p.resolveDisconnectTarget(ctx, profiles, strings.TrimSpace(target))
		if matchErr != nil {
			return nil, matchErr
		}
		chosen = []string{match}
	}
	removed := make([]string, 0, len(chosen))
	for _, name := range chosen {
		dir := filepath.Join(p.root, platformCreditProfilePrefix+name)
		acct, acctErr := loadPlatformCreditAccount(p.fs, filepath.Join(dir, "account.json"))
		if acctErr == nil && acct.Organization != "" {
			scope := name + "/" + acct.Organization
			if p.deleteSession != nil {
				if delErr := p.deleteSession(scope); delErr != nil && !errors.Is(delErr, gokeyring.ErrNotFound) {
					return removed, fmt.Errorf("remove Platform billing session for %s: %w", name, delErr)
				}
			}
			if p.deleteAPIKey != nil {
				if delErr := p.deleteAPIKey(scope); delErr != nil && !errors.Is(delErr, gokeyring.ErrNotFound) {
					return removed, fmt.Errorf("remove Platform API key for %s: %w", name, delErr)
				}
			}
		}
		if err := removePlatformDir(p.fs, dir); err != nil {
			return removed, fmt.Errorf("remove Platform profile %s: %w", name, err)
		}
		removed = append(removed, name)
	}
	return removed, nil
}

func removePlatformDir(fsys fsutil.FileSystem, dir string) error {
	entries, err := fsys.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		child := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			if err := removePlatformDir(fsys, child); err != nil {
				return err
			}
		} else if err := fsys.Remove(child); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := fsys.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (p platformCreditProfiles) resolveDisconnectTarget(ctx context.Context, profiles []string, target string) (string, error) {
	lowerTarget := strings.ToLower(target)
	var matches []string
	for _, name := range profiles {
		if name == target || strings.ToLower(name) == lowerTarget {
			return name, nil
		}
		dir := filepath.Join(p.root, platformCreditProfilePrefix+name)
		acct, err := loadPlatformCreditAccount(p.fs, filepath.Join(dir, "account.json"))
		if err == nil {
			if acct.Organization == target || (acct.Email != "" && strings.EqualFold(acct.Email, target)) {
				matches = append(matches, name)
				continue
			}
		}
		if data, readErr := fsutil.ReadSecureFile(p.fs, filepath.Join(dir, platformCreditDisplayFile), 4096); readErr == nil {
			var obs platformCreditDisplayObservation
			if json.Unmarshal(data, &obs) == nil && obs.Subject != "" && p.codexEmailForSubject != nil {
				if strings.EqualFold(p.codexEmailForSubject(ctx, obs.Subject), target) {
					matches = append(matches, name)
				}
			}
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("target %q matches multiple Platform profiles (%s); specify the profile name", target, strings.Join(matches, ", "))
	}
	return "", fmt.Errorf("Platform profile %q not found", target)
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
	if account.Subject != "" && (state.Grant == nil || account.Subject != state.Grant.Subject) {
		return platformCreditResult{Profile: profile, Status: "sign_in_required"}, nil
	}
	result := p.collect(ctx, profile, account, state.Billing)
	result.ProjectID = account.ProjectID
	result.FallbackDisabled = account.FallbackDisabled
	result.FallbackEnabled = !account.FallbackDisabled && account.ProjectID != "" && p.hasStoredAPIKey(scope)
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
	renewed.ProjectID = account.ProjectID
	renewed.FallbackDisabled = result.FallbackDisabled
	renewed.FallbackEnabled = result.FallbackEnabled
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
	if json.Unmarshal(data, &account) != nil || !platformCreditOrganization.MatchString(account.Organization) ||
		(account.ProjectID != "" && !openAIAPIProjectID.MatchString(account.ProjectID)) ||
		(account.Browser != "" && !filepath.IsAbs(account.Browser)) {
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
	action := "read"
	if connect {
		action = "connect"
	}
	return runPlatformCreditsAction(ctx, opts, action, jsonOutput, out, diagnostic)
}

func runPlatformCreditsAction(ctx context.Context, opts CodexAPICreditsCmd, action string, jsonOutput bool, out, diagnostic io.Writer) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	roots, err := userdirs.Default()
	if err != nil {
		return err
	}
	runner := newPlatformCreditProfiles(fsutil.OSFileSystem{}, roots.State)
	switch action {
	case "disconnect":
		removed, err := runner.disconnect(ctx, opts.Disconnect.Profile, opts.Disconnect.All)
		if err != nil {
			return err
		}
		return writePlatformCreditsDisconnect(out, removed, jsonOutput)
	case "connect":
		if opts.Connect.BrowserDataDir != "" {
			if !filepath.IsAbs(opts.Connect.BrowserDataDir) {
				return errors.New("provide an absolute path for --browser-data-dir")
			}
			if opts.Connect.Browser != "" || opts.Connect.Clearance || opts.Connect.ClearanceValue != nil {
				return errors.New("--browser-data-dir applies only to the existing-browser sign-in")
			}
		}
		if opts.Connect.ServiceAccount {
			if opts.Connect.APIKey || opts.Connect.NoFallback {
				return errors.New("use --service-account without --api-key or --no-fallback")
			}
			if os.Stdin == nil || !term.IsTerminal(os.Stdin.Fd()) {
				return errors.New("--service-account requires an interactive terminal")
			}
		}
		if opts.Connect.APIKey && opts.Connect.NoFallback {
			return errors.New("choose either --api-key or --no-fallback")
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
			fmt.Fprintln(diagnostic, "Sign in to OpenAI Platform in Billing Overview.")
		}
		var promptIn io.Reader
		if f := os.Stdin; f != nil && (term.IsTerminal(f.Fd()) || opts.Connect.APIKey) {
			promptIn = f
		}
		result, err := runner.connectWithOptions(ctx, platformCreditConnectOptions{
			Profile:        opts.Connect.Profile,
			Organization:   opts.Connect.Organization,
			ProjectID:      opts.Connect.ProjectID,
			ManualAPIKey:   opts.Connect.APIKey,
			ServiceAccount: opts.Connect.ServiceAccount,
			NoFallback:     opts.Connect.NoFallback,
			Browser:        browser,
			Clearance:      clearance,
			BrowserDataDir: opts.Connect.BrowserDataDir,
		}, promptIn, diagnostic)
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
	default:
		results, err := runner.read(ctx, opts.Read.Profile)
		if err != nil {
			return err
		}
		return writePlatformCredits(out, results, jsonOutput)
	}
}

func promptPlatformAPIKey(defaultProjectID string, input io.Reader, diagnostic io.Writer) (string, string, error) {
	if input == nil {
		return "", "", nil
	}
	isTTY := false
	var fd uintptr
	if file, ok := input.(*os.File); ok && term.IsTerminal(file.Fd()) {
		isTTY = true
		fd = file.Fd()
	}
	reader := bufio.NewReaderSize(input, 4097)
	projectID := defaultProjectID
	if projectID == "" {
		if diagnostic != nil {
			fmt.Fprint(diagnostic, "OpenAI Platform project ID (proj_..., leave blank to skip fallback): ")
		}
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", "", errors.New("could not read project ID")
		}
		projectID = strings.TrimSpace(line)
		if projectID == "" {
			return "", "", nil
		}
	}
	if diagnostic != nil {
		fmt.Fprintf(diagnostic, "Project key for %s (hidden), type create for a new service account, or leave blank to skip: ", projectID)
	}
	var raw []byte
	var err error
	if isTTY {
		raw, err = term.ReadPassword(fd)
		if diagnostic != nil {
			fmt.Fprintln(diagnostic)
		}
	} else {
		raw, err = reader.ReadSlice('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
	}
	if err != nil {
		clear(raw)
		return "", "", errors.New("could not read OpenAI API key")
	}
	key := strings.TrimSpace(string(raw))
	clear(raw)
	if key == "" {
		return "", "", nil
	}
	return projectID, key, nil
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
		suffix := ""
		switch {
		case result.FallbackEnabled:
			suffix = "  fallback:" + result.ProjectID
		case result.FallbackDisabled:
			suffix = "  fallback disabled"
		default:
			suffix = "  fallback key unavailable · cq codex api-credits connect " + result.Profile + " --api-key"
		}
		if _, err := fmt.Fprintf(out, "%s  %s  $%.2f%s\n", result.Profile, result.Reading.Organization, float64(result.Reading.AvailableMicros)/1_000_000, suffix); err != nil {
			return err
		}
	}
	return nil
}

func writePlatformCreditsDisconnect(out io.Writer, removed []string, jsonOutput bool) error {
	if jsonOutput {
		if removed == nil {
			removed = []string{}
		}
		return json.NewEncoder(out).Encode(map[string]any{"disconnected": removed})
	}
	if len(removed) == 0 {
		_, err := fmt.Fprintln(out, "No OpenAI Platform profiles connected.")
		return err
	}
	for _, name := range removed {
		if _, err := fmt.Fprintf(out, "Disconnected Platform profile %s.\n", name); err != nil {
			return err
		}
	}
	return nil
}
