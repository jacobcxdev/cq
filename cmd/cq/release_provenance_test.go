package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Source fixtures can be checked out with CRLF on Windows.
func readReleaseSource(path string) ([]byte, error) {
	body, err := os.ReadFile(path)
	return bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n")), err
}

func TestReleaseEmbedsCodexStage11Provenance(t *testing.T) {
	workflow, err := readReleaseSource("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	releaser, err := readReleaseSource("../../.goreleaser.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(workflow), "CODEX_STAGE11_PROVENANCE_SHA256") {
		t.Fatal("release workflow does not produce Codex Stage11 provenance")
	}
	if !strings.Contains(string(workflow), "TestCodexStage11LifecycleCorpusSmoke") ||
		!strings.Contains(string(workflow), "TestCodexStage11ReviewedManifestMatchesCorpusAuthority") {
		t.Fatal("release workflow does not verify full Stage11 provenance authority")
	}
	if !strings.Contains(string(releaser), "codexStage11CorpusBuildProvenanceSHA256={{ .Env.CODEX_STAGE11_PROVENANCE_SHA256 }}") {
		t.Fatal("GoReleaser does not embed Codex Stage11 provenance")
	}
	command := exec.Command("go", "run", "../../.github/scripts/codex-stage11-provenance.go", "0.21.3", "../../internal/proxy/testdata/codex_stage11_reviewed_manifest.json")
	output, err := command.Output()
	if err != nil {
		t.Fatalf("calculate release provenance: %v", err)
	}
	const reviewed = "bb44beba8777c53101f880e4d5c039cc976cf43d4f99cbd129850cddfc224969\n"
	if !bytes.Equal(output, []byte(reviewed)) {
		t.Fatalf("release provenance = %q, want %q", output, reviewed)
	}
}

func TestReleaseDoesNotEmbedAntigravityCredentials(t *testing.T) {
	for _, path := range []string{"../../.github/workflows/ci.yml", "../../.github/workflows/extended-ci.yml", "../../.github/workflows/release.yml", "../../.goreleaser.yml"} {
		data, err := readReleaseSource(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "GEMINI_ANTIGRAVITY_CLIENT_SECRET") || strings.Contains(string(data), "geminiOAuthClientSecret") {
			t.Errorf("%s still supplies Antigravity credentials outside the CLI", path)
		}
	}
}

func TestReleaseBindsReviewedNativeCompanionToCask(t *testing.T) {
	for _, name := range []string{"release", "extended-ci"} {
		workflow, err := readReleaseSource("../../.github/workflows/" + name + ".yml")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(workflow), `CQ_NATIVE_NETWORK_PIN=$(jq -c . `) ||
			!strings.Contains(string(workflow), `resolve-native-network.sh`) ||
			strings.Contains(string(workflow), `.github/native-network-release.json`) {
			t.Fatalf("%s workflow does not derive the companion pin from the release asset", name)
		}
		if !strings.Contains(string(workflow), "TestHomebrewCompanionReconciliation") {
			t.Fatalf("%s workflow does not run the companion upgrade regression", name)
		}
	}
	releaser, err := readReleaseSource("../../.goreleaser.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(releaser), "pin = JSON.parse(<<~'JSON')\n              {{ .Env.CQ_NATIVE_NETWORK_PIN }}") {
		t.Fatal("CQ Cask does not bind companion reconciliation to its release pin")
	}
}

func TestHomebrewServiceLeavesListenerToRuntimeSupervisor(t *testing.T) {
	releaser, err := readReleaseSource("../../.goreleaser.yml")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(releaser), `sockets `) {
		t.Fatal("Homebrew service claims runtime supervisor listener")
	}
}

func TestReleaseBuildsCompletePackageArtifacts(t *testing.T) {
	workflow, err := readReleaseSource("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	releaser, err := readReleaseSource("../../.goreleaser.yml")
	if err != nil {
		t.Fatal(err)
	}
	releaserText := string(releaser)
	for _, required := range []string{
		"id: cq\n",
		"-X main.version={{ .Version }}",
		"goos:\n      - darwin\n      - linux\n      - windows",
		"goarch:\n      - amd64\n      - arm64",
		"format_overrides:",
		"goos: windows",
		"formats: [zip]",
	} {
		if !strings.Contains(releaserText, required) {
			t.Fatalf("GoReleaser missing %q", required)
		}
	}
	if strings.Contains(releaserText, "id: cq-install") || strings.Contains(releaserText, "headroom-ai") || strings.Contains(releaserText, "python@3") {
		t.Fatal("release artifact targets or optional dependency separation differ")
	}
	workflowText := string(workflow)
	for _, required := range []string{
		"goreleaser/goreleaser-action@v7",
		"runs-on: windows-latest",
		"runs-on: ubuntu-24.04-arm",
		`CQ_LINUX_USE_EXISTING_USER_MANAGER: "1"`,
		"wix --version 5.0.2",
		`.\.github\scripts\build-windows-msi.ps1`,
		"architecture: amd64",
		"architecture: arm64",
		`cq_${version}_windows_${architecture}.msi`,
		"go run ./internal/tools/wingetmanifest",
		"gh release upload",
		`archive="cq_${version}_darwin_${arch}.tar.gz"`,
		`.github/scripts/validate-linux-install.sh "$GITHUB_REF_NAME" "$previous_tag"`,
		`.\.github\scripts\validate-windows-install.ps1`,
		"secrets.WINGET_PKGS_TOKEN",
		"microsoft/winget-pkgs",
		`bash .github/scripts/submit-winget-manifest.sh "$manifest_dir"`,
	} {
		if !strings.Contains(workflowText, required) {
			t.Fatalf("release workflow missing %q", required)
		}
	}
	for _, required := range []string{"windows-packages:", "windows-acceptance:", "linux-install:", "windows-deployed:", "winget-publish:"} {
		if !strings.Contains(workflowText, required) {
			t.Fatalf("release workflow missing native lifecycle job %q", required)
		}
	}
}

func TestWindowsMSIPackageOwnsCompleteLifecycle(t *testing.T) {
	source, err := readReleaseSource("../../packaging/windows/cq.wxs")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	for _, required := range []string{
		`Scope="perUser"`,
		`Version="$(var.CQVersion)"`,
		`Source="$(var.CQExecutable)"`,
		`Name="PATH"`,
		`Value="[INSTALLFOLDER]"`,
		`Value="&quot;[#CQExe]&quot; service install --owner=winget"`,
		`Value="&quot;[#CQExe]&quot; service uninstall --owner=winget"`,
		`Value="&quot;[#CQExe]&quot; service __package-committed"`,
		`BinaryRef="Wix4UtilCA_$(sys.BUILDARCHSHORT)"`,
		`Execute="rollback"`,
		`Execute="commit"`,
		`Return="check"`,
		`<MajorUpgrade`,
		`Condition="NOT Installed"`,
		`Condition="Installed AND REMOVE~=&quot;ALL&quot; AND NOT UPGRADINGPRODUCTCODE"`,
		`Value="&quot;[#CQExe]&quot; service __package-rollback"`,
		`Condition="NOT Installed AND (WIX_UPGRADE_DETECTED OR CQLegacyRemoved)"`,
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("Windows MSI missing %q", required)
		}
	}
	if strings.Count(text, `DllEntry="WixQuietExec"`) != 4 || strings.Contains(text, `ExeCommand="service `) {
		t.Fatal("Windows MSI must launch install, uninstall, rollback, and commit service actions without a console")
	}
	for _, forbidden := range []string{"SignTool", "notar", "App Store Connect"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("Windows MSI depends on forbidden release mechanism %q", forbidden)
		}
	}
}

func TestWindowsMSIRecoversUnmanagedProxyBeforeReplacingFiles(t *testing.T) {
	source, err := readReleaseSource("../../packaging/windows/cq.wxs")
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		`Action="RestoreCQProxy" Sequence="1501" Condition="NOT Installed"`,
		`Action="StopCQProxy" Before="InstallValidate" Condition="NOT Installed"`,
		`Action="RestoreCQOnError" OnExit="error"`,
		`Action="RestoreCQOnCancel" OnExit="cancel"`,
		`<InstallExecute Sequence="1503" Condition="NOT Installed"`,
		`Action="RemovePatchedLegacyCQ" Sequence="1504"`,
		`<InstallExecuteAgain Sequence="4400" Condition="NOT Installed"`,
		`Action="CommitCQProxy" After="PublishProduct" Condition="NOT Installed"`,
		`Schedule="afterInstallExecuteAgain"`,
		`Id="MSIRESTARTMANAGERCONTROL" Value="DisableShutdown"`,
		`Id="RestoreCQProxy" BinaryRef="CQMSIService" ExeCommand="__msi-proxy restore [ProductCode]" Execute="rollback"`,
		`Id="StopCQProxy" BinaryRef="CQMSIService" ExeCommand="__msi-proxy prepare [ProductCode]" Execute="immediate"`,
		`Id="CommitCQProxy" BinaryRef="CQMSIService" ExeCommand="__msi-proxy commit [ProductCode]" Execute="commit"`,
	} {
		if !strings.Contains(string(source), required) {
			t.Errorf("MSI proxy recovery is missing %s", required)
		}
	}
}

func TestReleaseArchivesContainOnlyCQExecutable(t *testing.T) {
	releaser, err := readReleaseSource("../../.goreleaser.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(releaser), "    files:\n      - none*\n") {
		t.Fatal("GoReleaser archives include default metadata files")
	}
}

func TestReleaseDoesNotDependOnAppStoreConnect(t *testing.T) {
	workflow, err := readReleaseSource("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	releaser, err := readReleaseSource("../../.goreleaser.yml")
	if err != nil {
		t.Fatal(err)
	}
	workflowText := string(workflow)
	combined := string(releaser) + workflowText
	for _, forbidden := range []string{
		"notarize:",
		"MACOS_SIGN_P12",
		"MACOS_SIGN_PASSWORD",
		"MACOS_NOTARY_ISSUER_ID",
		"MACOS_NOTARY_KEY_ID",
		"MACOS_NOTARY_KEY",
	} {
		if strings.Contains(combined, forbidden) {
			t.Fatalf("release depends on Apple release credential %q", forbidden)
		}
	}
	for _, required := range []string{
		`archive="cq_${version}_darwin_${arch}.tar.gz"`,
		`go version -m "${verification_dir}/cq"`,
		"github.com/jacobcxdev/cq/cmd/cq",
	} {
		if !strings.Contains(workflowText, required) {
			t.Fatalf("release does not verify Darwin artifact %q", required)
		}
	}
}

func TestReleasePublishesHomebrewCaskLifecycle(t *testing.T) {
	releaser, err := readReleaseSource("../../.goreleaser.yml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(releaser)
	if strings.Contains(text, "brews:") || !strings.Contains(text, "homebrew_casks:") {
		t.Fatal("GoReleaser does not publish only a Homebrew Cask")
	}
	for _, required := range []string{
		"binaries:",
		"- cq",
		"custom_block: |",
		"installer script:",
		"uninstall(script:",
		`executable: "/bin/bash"`,
		`set -euo pipefail`,
		`attributes=$(/usr/bin/xattr "$source")`,
		`/usr/bin/xattr -d com.apple.quarantine "$source"`,
		`echo "cq remains quarantined after installation"`,
		`if [[ ! -L "$target" || ! "$target" -ef "$source" ]]; then`,
		`"$source" service install --owner=homebrew "--service-executable=$target"`,
		`if [[ "$linked" == 1 && -L "$target" && "$target" -ef "$source" ]]; then`,
		`if [[ ! -x "$source" || ! "$target" -ef "$source" ]]; then`,
		`"$source" service uninstall --owner=homebrew "--service-executable=$target"`,
		`"#{HOMEBREW_CASKROOM}/#{token}/{{ .Version }}/cq", "#{HOMEBREW_PREFIX}/bin/cq"`,
		`CQ removal requires its verified package executable`,
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("Homebrew Cask missing %q", required)
		}
	}
	if !strings.Contains(text, "skip_upload: true") {
		t.Fatal("GoReleaser publishes the unformatted generated Homebrew Cask")
	}
	if strings.Contains(text, "hooks:") || strings.Contains(text, "generated_script") {
		t.Fatal("Homebrew Cask uses sandboxed hooks or prematurely evaluates staged paths")
	}
	if count := strings.Count(text, "|| true"); count != 0 {
		t.Fatalf("Homebrew Cask has %d fail-open commands, want none", count)
	}
	if strings.Contains(text, "/usr/bin/sudo") {
		t.Fatal("Homebrew Cask uninstall backstop requires privilege escalation")
	}

	workflow, err := readReleaseSource("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	workflowText := string(workflow)
	for _, required := range []string{
		`for token in cq-network cq; do`,
		`.github/scripts/format-homebrew-cask.sh "$cask"`,
		`GH_TOKEN="$HOMEBREW_TAP_TOKEN" bash .github/scripts/publish-homebrew-casks.sh "$GITHUB_WORKSPACE/dist/homebrew/Casks"`,
		"secrets.HOMEBREW_TAP_TOKEN",
		"brew audit --cask --strict jacobcxdev/tap/cq",
		`.github/scripts/validate-homebrew-cask.sh "$PWD/dist/homebrew/Casks/cq.rb" "$archive"`,
	} {
		if !strings.Contains(workflowText, required) {
			t.Fatalf("Homebrew Cask publish workflow missing %q", required)
		}
	}
}

func TestReleaseRequiresVerifiedDistributionWrites(t *testing.T) {
	for _, publisher := range []string{"publish-homebrew-casks", "submit-winget-manifest"} {
		source, err := readReleaseSource("../../.github/scripts/" + publisher + ".sh")
		if err != nil {
			t.Fatal(err)
		}
		text := string(source)
		if !strings.Contains(text, `bash "$scripts/verified-commit.sh"`) {
			t.Fatalf("%s bypasses verified commit publication", publisher)
		}
		if strings.Contains(text, "git commit") || strings.Contains(text, "--method PUT") {
			t.Fatalf("%s retained an unsigned commit path", publisher)
		}
	}
	submitter, err := readReleaseSource("../../.github/scripts/submit-winget-manifest.sh")
	if err != nil {
		t.Fatal(err)
	}
	text := string(submitter)
	permissionIndex := strings.Index(text, `bash "$scripts/check-winget-permissions.sh"`)
	firstWriteIndex := strings.Index(text, `gh repo fork "$repository" --clone=false`)
	if permissionIndex < 0 || firstWriteIndex < permissionIndex {
		t.Fatal("WinGet publication does not verify fork permissions before writes")
	}
	if strings.Contains(text, "--assignee") {
		t.Fatal("automated WinGet publication requires upstream assignment permission")
	}
	for _, workflow := range []string{"pr", "extended-ci"} {
		source, err := readReleaseSource("../../.github/workflows/" + workflow + ".yml")
		if err != nil {
			t.Fatal(err)
		}
		for _, fixture := range []string{"verified-commit", "winget-permissions", "publish-homebrew-casks", "submit-winget-manifest"} {
			if !strings.Contains(string(source), "bash .github/scripts/test-"+fixture+".sh") {
				t.Fatalf("%s workflow omits %s publication regression checks", workflow, fixture)
			}
		}
	}
}

func TestHomebrewCaskFormatterChecksTappedBytes(t *testing.T) {
	script, err := readReleaseSource("../../.github/scripts/format-homebrew-cask.sh")
	if err != nil {
		t.Fatal(err)
	}
	text := string(script)
	for _, required := range []string{
		`set -euo pipefail`,
		`refusing to replace existing $formatting_tap tap`,
		`brew tap-new --no-git "$formatting_tap"`,
		`brew untap "$formatting_tap"`,
		`cp "$1" "$formatting_root/Casks/$token.rb"`,
		`brew style --fix "$formatting_tap/$token"`,
		`brew style "$formatting_tap/$token"`,
		`cp "$formatting_root/Casks/$token.rb" "$1"`,
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("Homebrew Cask formatter missing %q", required)
		}
	}
	formatIndex := strings.Index(text, `brew style --fix "$formatting_tap/$token"`)
	checkIndex := strings.Index(text, `brew style "$formatting_tap/$token"`)
	copyIndex := strings.Index(text, `cp "$formatting_root/Casks/$token.rb" "$1"`)
	if formatIndex >= checkIndex || checkIndex >= copyIndex {
		t.Fatal("Homebrew Cask formatter does not check formatted bytes before returning them")
	}
}

func TestNativeCompanionPinRejectsChangedSource(t *testing.T) {
	script, err := readReleaseSource("../../.github/scripts/prepare-native-network.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, gate, ok := strings.Cut(string(script), "# Release assets must match the current native tree; CI fixtures test packaging only.\n")
	if !ok {
		t.Fatal("native release has no source-tree gate")
	}
	gate, _, ok = strings.Cut(gate, `release_api=$(gh release view`)
	if !ok {
		t.Fatal("native source gate does not precede asset retrieval")
	}
	directory := t.TempDir()
	git := `#!/bin/sh
case "$*" in
  "fetch --no-tags origin $source_commit") exit "${FETCH_ERROR:-0}" ;;
  "rev-parse --verify FETCH_HEAD^{commit}") echo "${FETCH_COMMIT:-$source_commit}" ;;
  "rev-parse --verify $source_commit:native/macos-network") echo source-tree ;;
  "rev-parse --verify HEAD:native/macos-network") echo "${CURRENT_TREE:-source-tree}" ;;
  "diff --quiet HEAD -- native/macos-network") exit "${DIRTY:-0}" ;;
  "ls-files --others --exclude-standard -- native/macos-network") printf '%s' "${UNTRACKED:-}" ;;
  *) echo "unexpected git operation: $*" >&2; exit 99 ;;
esac
`
	if err := os.WriteFile(filepath.Join(directory, "git"), []byte(git), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		env  []string
		fail bool
	}{
		{name: "unchanged native tree on a Go-only release"},
		{name: "changed native tree", env: []string{"CURRENT_TREE=changed-tree"}, fail: true},
		{name: "uncommitted native edit", env: []string{"DIRTY=1"}, fail: true},
		{name: "untracked native source", env: []string{"UNTRACKED=native/macos-network/new.swift"}, fail: true},
		{name: "wrong fetched commit", env: []string{"FETCH_COMMIT=wrong-commit"}, fail: true},
		{name: "failed source fetch", env: []string{"FETCH_ERROR=1"}, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := exec.Command("bash", "-c", "set -euo pipefail\ngit() { sh ./git \"$@\"; }\n"+gate)
			command.Dir = directory
			command.Env = append(os.Environ(), "source_commit="+strings.Repeat("a", 40), "published_fixture=")
			command.Env = append(command.Env, tc.env...)
			output, err := command.CombinedOutput()
			if (err != nil) != tc.fail {
				t.Fatalf("source gate failure = %v, want %v: %s", err, tc.fail, output)
			}
		})
	}
}

func TestHomebrewCaskValidationFailsClosed(t *testing.T) {
	script, err := readReleaseSource("../../.github/scripts/validate-homebrew-cask.sh")
	if err != nil {
		t.Fatal(err)
	}
	text := string(script)
	for _, required := range []string{
		`validation_caskroom="$(brew --caskroom)/$validation_token"`,
		`installed_casks=$(brew list --cask)`,
		`installed_taps=$(brew tap)`,
		`validation Cask cleanup failed`,
		`validation Caskroom cleanup failed`,
		`validation binary cleanup failed`,
		`validation tap cleanup failed`,
		`validation temporary directory cleanup failed`,
		`%w[install uninstall].each do |action|`,
		`unless text.scan(command).length == 1`,
		`abort "missing supported installer artifact"`,
		`abort "missing supported uninstall artifact"`,
		`abort "CQ lifecycle command survived validation isolation"`,
		`abort "production CQ binary path survived validation isolation"`,
		`abort "production CQ launchd label survived validation isolation"`,
		"brew uninstall --cask --force \"$validation_token\"\n[[ ! -e \"$validation_binary\" && ! -L \"$validation_binary\" ]]",
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("Homebrew Cask validation missing fail-closed guard %q", required)
		}
	}
	if strings.Contains(text, `find "$validation_binary" -depth -delete`) {
		t.Fatal("Homebrew Cask validation deletes verified package before uninstall")
	}
}

func TestReleasePublishesAfterNativePackageProof(t *testing.T) {
	releaser, err := readReleaseSource("../../.goreleaser.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(releaser), "release:\n  draft: true") {
		t.Fatal("GoReleaser does not stage release as a draft")
	}
	for _, required := range []string{
		"use_existing_draft: true",
		"replace_existing_artifacts: true",
	} {
		if !strings.Contains(string(releaser), required) {
			t.Fatalf("GoReleaser draft is not retry-safe: missing %q", required)
		}
	}

	workflow, err := readReleaseSource("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(workflow)
	for _, required := range []string{
		"args: release --clean --skip=publish",
		`.github/scripts/validate-homebrew-install.sh`,
		`gh release view "$RELEASE_TAG" --json tagName,isDraft,assets`,
		`gh release edit "$RELEASE_TAG" --draft=false`,
		"assemble-release-checksums.py",
		`false) echo "Release $RELEASE_TAG already public; resuming publication" ;;`,
		`.github/scripts/format-homebrew-cask.sh "$cask"`,
		`for arch in amd64 arm64; do`,
		`needs: [macos-bundles, windows-acceptance, release-regressions]`,
		`needs: [publish, windows-packages]`,
		`needs: [windows-deployed, linux-install]`,
		`test "$(jq '.assets | length' <<<"$release")" -ge 14`,
		`git fetch --force --tags origin`,
	} {
		if !strings.Contains(text, required) {
			t.Errorf("release workflow missing macOS publication gate %q", required)
		}
	}
	_, deployed, ok := strings.Cut(text, "\n  windows-deployed:\n")
	if !ok || !strings.Contains(deployed, "-VerifyLegacyRollback -VerifyDesktopCommit") || strings.Count(text, "-VerifyLegacyRollback") != 1 {
		t.Error("test rollback exactly once against the deployed Windows installer")
	}
	if count := strings.Count(text, "args: release --clean"); count != 1 {
		t.Errorf("release workflow builds artifacts %d times, want one exact draft build", count)
	}
	if strings.Contains(text, "[IO.File]::WriteAllLines($checksums") {
		t.Error("release workflow rewrites checksums with platform-native CRLF endings")
	}
	for _, unsafe := range []string{
		`grep -Fvx "$RELEASE_TAG" | head -1`,
		`grep -Fvx "$GITHUB_REF_NAME" | head -1`,
	} {
		if strings.Contains(text, unsafe) {
			t.Errorf("release workflow uses pipefail-unsafe previous-tag selection %q", unsafe)
		}
	}
	for _, selector := range []struct {
		text string
		want int
	}{
		{text: "--exclude-drafts", want: 4},
		{text: "--exclude-pre-releases", want: 4},
		{text: "--limit 100", want: 4},
		{text: "sort_by(.parts) | last | .tagName", want: 2},
		{text: "Sort-Object Version -Descending | Select-Object -First 1", want: 1},
	} {
		if count := strings.Count(text, selector.text); count != selector.want {
			t.Errorf("release workflow uses published-release selector %q %d times, want %d", selector.text, count, selector.want)
		}
	}
	if count := strings.Count(text, "git fetch --force --tags origin"); count != 2 {
		t.Errorf("release workflow refreshes tag inventory %d times, want Linux and Windows deployment jobs", count)
	}
	releaseStart := strings.Index(text, "\n  homebrew-lifecycle:\n")
	publishStart := strings.Index(text, "\n  publish:\n")
	if releaseStart < 0 || publishStart <= releaseStart || !strings.Contains(text[releaseStart:publishStart], "fetch-depth: 0") {
		t.Error("release job does not fetch prior tags for upgrade validation")
	}
	styleIndex := strings.Index(text, "- name: Format draft Homebrew Casks before testing")
	lifecycleIndex := strings.Index(text, ".github/scripts/validate-homebrew-install.sh")
	artifactIndex := strings.Index(text, "name: release-homebrew-inputs")
	if styleIndex < 0 || artifactIndex <= styleIndex || releaseStart <= artifactIndex || lifecycleIndex <= releaseStart ||
		!strings.Contains(text[artifactIndex:releaseStart], "dist/previous-cq.rb") ||
		!strings.Contains(text[releaseStart:lifecycleIndex], `cp dist/previous-cq.rb "$previous_root/cq.rb"`) {
		t.Error("release workflow does not validate formatted Homebrew Cask bytes")
	}
	publishEnd := strings.Index(text[publishStart+1:], "\n      - name: Audit published Homebrew Cask\n")
	if publishStart < 0 || publishEnd < 0 {
		t.Fatal("release workflow publish job is missing")
	}
	publishBlock := text[publishStart : publishStart+1+publishEnd]
	if strings.Contains(publishBlock, "format-homebrew-cask.sh") {
		t.Error("publication reformats shared Cask files")
	}
	if strings.Contains(publishBlock, `releases/tags/${RELEASE_TAG}`) {
		t.Error("release workflow queries the public-only tag endpoint before publishing its draft")
	}
}

func TestCICoversSupportedNativePlatforms(t *testing.T) {
	workflow, err := readReleaseSource("../../.github/workflows/extended-ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(workflow)
	for _, required := range []string{
		"runs-on: macos-15",
		"runner: ubuntu-24.04",
		"runner: ubuntu-24.04-arm",
		"architecture: amd64",
		"architecture: arm64",
		"runner: windows-latest",
		"runner: windows-11-arm",
		"kernel.apparmor_restrict_unprivileged_userns",
		"TestLinuxAcceptanceConfinementUsesNamespacesRelaysAndLandlock",
		"TestLinuxAcceptanceCancellationReapsDescendants",
		"CQ_NATIVE_WINDOWS_SCHEDULER_TEST",
		"validate-windows-msi.ps1",
		"go build ./...",
		"go vet ./...",
		"go test -race -count=1 ./internal/proxy ./...",
		"./internal/installer",
		"./cmd/cq-install",
	} {
		if !strings.Contains(text, required) {
			t.Errorf("CI missing native platform gate %q", required)
		}
	}
	for _, forbidden := range []string{
		"self-hosted",
		"bespoke",
		"Provide pinned Go path",
		"apparmor_parser",
		"aa-exec",
		"sysctl -w",
		"-skip '^TestLinuxAcceptanceConfinement",
	} {
		if strings.Contains(text, forbidden) {
			t.Errorf("CI uses forbidden platform bypass %q", forbidden)
		}
	}
	if strings.Contains(text, `grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | head -1`) {
		t.Error("CI uses pipefail-unsafe previous-tag selection")
	}
	if !strings.Contains(text, "done < <(git tag --sort=-v:refname)") {
		t.Error("CI does not use pipe-safe previous-tag selection")
	}
	if count := strings.Count(text, "runs-on: macos-15"); count != 4 {
		t.Fatalf("CI has %d macOS jobs, want native companion, package build, Codex and Homebrew", count)
	}
	linux, windows, found := strings.Cut(text, "\n  windows:\n")
	if !found {
		t.Fatal("no Windows CI job")
	}
	windows, _, _ = strings.Cut(windows, "\n  windows-msi:\n")
	if strings.Count(linux, "go test -race -count=1 ./internal/proxy ./...") != 1 {
		t.Error("Linux must run the full race suite once per architecture")
	}
	for _, part := range []string{"lane: [proxy, other]", "go list ./...", `($_ -cmatch '/internal/proxy$') -eq $proxy`,
		"go test -race -count=1 -v @packages", "$LASTEXITCODE", "Missing passing Windows test"} {
		if !strings.Contains(windows, part) {
			t.Errorf("incomplete Windows race partition: missing %s", part)
		}
	}
	for _, line := range strings.Split(windows, "\n") {
		if strings.Contains(line, "go test -race") && (strings.Contains(line, " -run") || strings.Contains(line, " -skip") || strings.Contains(line, " -short")) {
			t.Errorf("Windows race run excludes cases in %s", line)
		}
	}
	for _, check := range []string{"TestDesktopDelegationNativeWebSocket", "TestRemoteSubmissionRecovery", "TestWindowsTaskFolderSecurityLifecycleNative"} {
		if !strings.Contains(windows, check) {
			t.Errorf("Windows CI must check for a passing %s", check)
		}
	}
}

func TestTrustedValidationAndManualReleaseTriggers(t *testing.T) {
	for _, path := range []string{
		"../../.github/workflows/ci.yml",
		"../../.github/workflows/release.yml",
	} {
		workflow, err := readReleaseSource(path)
		if err != nil {
			t.Fatal(err)
		}
		header, _, ok := strings.Cut(string(workflow), "\njobs:\n")
		if !ok {
			t.Fatalf("%s has no jobs section", path)
		}
		if !strings.Contains(header, "\n  workflow_dispatch:\n") {
			t.Errorf("%s is not manually dispatched", path)
		}
		if strings.HasSuffix(path, "/ci.yml") {
			if !strings.Contains(header, "\n  push:\n    branches: [main]\n") {
				t.Error("candidate CI must populate trusted default-branch caches")
			}
		} else if strings.Contains(header, "\n  push:\n") {
			t.Error("release publication must remain manually dispatched")
		}
		for _, automatic := range []string{"\n  pull_request:\n", "\n  schedule:\n"} {
			if strings.Contains(header, automatic) {
				t.Errorf("%s retains automatic trigger %q", path, strings.TrimSpace(automatic))
			}
		}
	}
}

func TestNativeInstallationScriptsHaveExactCleanupGuards(t *testing.T) {
	windows, err := readReleaseSource("../../.github/scripts/validate-windows-install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	linux, err := readReleaseSource("../../.github/scripts/validate-linux-install.sh")
	if err != nil {
		t.Fatal(err)
	}
	windowsText := string(windows)
	for _, required := range []string{
		"finally",
		`\cq\Proxy`,
		`\cq\Refresh`,
		"Get-CimInstance Win32_Process",
		"Get-CQARPEntries",
		"msiexec.exe",
		"Set-PrivateTree",
		"if ($ownsCQTasks)",
		"if ($ownsWinGetPackage)",
		"Remove-Item -LiteralPath $temporaryRoot -Recurse -Force",
		"native-transport-probe.go",
		`$local = [Environment]::GetFolderPath("LocalApplicationData")`,
		`$roaming = [Environment]::GetFolderPath("ApplicationData")`,
		`$homePath = [Environment]::GetFolderPath("UserProfile")`,
		`$codexRoot = Join-Path $homePath ".codex"`,
		`$installedCQ = Join-Path $local "Programs\cq\cq.exe"`,
		`"HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\*"`,
		`"HKLM:\Software\Microsoft\Windows\CurrentVersion\Uninstall\*"`,
		`"HKCU:\Software\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall\*"`,
		`"HKLM:\Software\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall\*"`,
		`$displayName = $_.PSObject.Properties["DisplayName"]`,
		`$publisher = $_.PSObject.Properties["Publisher"]`,
		`$pathSeparators = [char[]]@("\", "/")`,
		`TrimEnd($pathSeparators)`,
		`Remove-ValidationPath -Path $codexRoot`,
		`Remove-ValidationPath -Path $roamingCQ`,
		`Remove-ValidationPath -Path $localCQ`,
		`$SkipWinGet`,
		`DiagOutputDir`,
		`-Filter "WinGet*.log"`,
		`"install", "--manifest", $PreviousManifestPath`,
		`"upgrade", "--manifest", $ManifestPath`,
		`$productCode = [string]$installedEntry.PSChildName`,
		`"uninstall", "--product-code", $productCode`,
		`github.com/jacobcxdev/cq/cmd/cq-install@v$Version`,
		"PreviousGoVersion",
		"GetSecurityDescriptor(4)",
		"EnginePID",
		`$runLevelProperty = $principal.PSObject.Properties["RunLevel"]`,
		"LocalManifestFiles",
		`@(Get-CQARPEntries).Count`,
	} {
		if !strings.Contains(windowsText, required) {
			t.Errorf("Windows installation script missing cleanup/proof %q", required)
		}
	}
	withoutSafeARPCounts := strings.ReplaceAll(windowsText, `@(Get-CQARPEntries).Count`, "")
	if strings.Contains(withoutSafeARPCounts, `(Get-CQARPEntries).Count`) {
		t.Error("Windows installation script reads Count from potentially null or scalar pipeline output")
	}
	if strings.Contains(windowsText, "& $Path install --owner=winget") {
		t.Fatal("Windows native validation bypasses WinGet")
	}
	if strings.Contains(windowsText, "$principal.RunLevel") {
		t.Fatal("Windows deployment validation requires optional RunLevel XML property")
	}
	for _, redirected := range []string{
		`$shellKey.SetValue("AppData"`,
		`$shellKey.SetValue("Local AppData"`,
		`$environmentKey.SetValue("USERPROFILE"`,
	} {
		if strings.Contains(windowsText, redirected) {
			t.Errorf("Windows deployment validation redirects native user profile with %q", redirected)
		}
	}
	windowsMSI, err := readReleaseSource("../../.github/scripts/validate-windows-msi.ps1")
	if err != nil {
		t.Fatal(err)
	}
	windowsMSIText := string(windowsMSI)
	for _, required := range []string{
		"Stop-ScheduledTask",
		"Unregister-ScheduledTask",
	} {
		if !strings.Contains(windowsMSIText, required) {
			t.Errorf("Windows MSI validation cleanup missing non-native task operation %q", required)
		}
	}
	if strings.Contains(windowsMSIText, "& schtasks.exe") {
		t.Error("Windows MSI validation cleanup leaks expected missing-task exit status")
	}
	foregroundIndex := strings.Index(windowsMSIText, `Start-Process -FilePath $serviceProbe -ArgumentList @("proxy", "start")`)
	directInstallIndex := strings.Index(windowsMSIText, `Invoke-MSICommand $serviceProbe @("service", "install", "--owner=winget")`)
	directUninstallIndex := strings.Index(windowsMSIText, `Invoke-MSICommand $serviceProbe @("service", "uninstall", "--owner=winget")`)
	msiInstallIndex := strings.Index(windowsMSIText, `Invoke-MSI -Action install -Path $PreviousMSI`)
	if foregroundIndex < 0 || directInstallIndex < foregroundIndex || directUninstallIndex < directInstallIndex || msiInstallIndex < directUninstallIndex {
		t.Error("Windows MSI validation does not expose and clean direct service lifecycle before installer execution")
	}
	for _, script := range []struct {
		text    string
		seal    string
		fixture string
	}{
		{text: windowsText, seal: "Set-PrivateTree -Root $localCQ", fixture: "fixtures --config"},
		{text: windowsMSIText, seal: "Set-PrivateTree -Root $localCQ", fixture: `"fixtures", "--config"`},
	} {
		sealIndex := strings.Index(script.text, script.seal)
		fixtureIndex := strings.Index(script.text, script.fixture)
		if sealIndex < 0 || fixtureIndex < 0 || sealIndex > fixtureIndex {
			t.Errorf("Windows installation script does not seal fixture state before initialisation: %q", script.seal)
		}
	}
	homebrewInstall, err := readReleaseSource("../../.github/scripts/validate-homebrew-install.sh")
	if err != nil {
		t.Fatal(err)
	}
	homebrewText := string(homebrewInstall)
	for _, required := range []string{
		`Digest::SHA256.file(live).hexdigest == package_digest`,
		`status["active_runtime_version"] == expected_version`,
		`Digest::SHA256.file(path).hexdigest == digest`,
		`brew reinstall --cask "$validation_tap/cq"`,
		`"$($installed_cq service status --json | jq -er '.proxy.pid')" == "$proxy_pid"`,
		`jq . <<<"$status_json" >&2`,
		`tail -n 80 "$log" >&2`,
	} {
		if !strings.Contains(homebrewText, required) {
			t.Errorf("Homebrew installation script missing identity/diagnostic proof %q", required)
		}
	}
	linuxText := string(linux)
	for _, required := range []string{
		"trap cleanup EXIT INT TERM",
		`echo "missing required command: $command" >&2`,
		`export PATH="$GOBIN:$PATH"`,
		`systemd_executable=/usr/lib/systemd/systemd`,
		`echo "systemd user manager unavailable: $systemd_executable" >&2`,
		`"$systemd_executable" --user --unit=basic.target`,
		"cq-proxy.service",
		"cq-refresh.service",
		"cq-refresh.timer",
		"systemctl --user daemon-reload",
		`grep -F "cq-proxy.service" "/proc/$proxy_pid/cgroup"`,
		"find \"$temporary_root\" -depth -delete",
		"native-transport-probe.go",
		`export CODEX_HOME="$HOME/.codex"`,
		`use_existing_user_manager=${CQ_LINUX_USE_EXISTING_USER_MANAGER:-}`,
		`if [[ "$use_existing_user_manager" == "1" ]]; then`,
		`[[ "$("$installed_cq" --version)" == "$version" ]]`,
	} {
		if !strings.Contains(linuxText, required) {
			t.Errorf("Linux installation script missing cleanup/proof %q", required)
		}
	}
	if strings.Contains(linuxText, `== "v$version"`) {
		t.Error("Linux installation script expects a version prefix not printed by cq")
	}
	if strings.Contains(linuxText, "for command in go jq systemctl systemd readlink") {
		t.Error("Linux installation script requires systemd daemon on PATH")
	}
	isolatedManagerEnvironment := `else
  unset DBUS_SESSION_BUS_ADDRESS SSH_AUTH_SOCK
  export HOME="$temporary_root/home"`
	if !strings.Contains(linuxText, isolatedManagerEnvironment) {
		t.Error("Linux installation script does not isolate user-manager session transport before temporary HOME")
	}
}

func TestLinuxNativeInstallAcceptsMissingPreviousVersion(t *testing.T) {
	script, err := readReleaseSource("../../.github/scripts/validate-linux-install.sh")
	if err != nil {
		t.Fatal(err)
	}
	// Isolate command discovery inside Bash, after the shell has resolved its own tools.
	command := exec.Command("bash", "-s", "--", "0.30.1")
	command.Dir = t.TempDir()
	command.Stdin = strings.NewReader("PATH=$PWD\n" + string(script))
	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatal("validation unexpectedly succeeded without Go")
	}
	if strings.Contains(string(output), "unbound variable") {
		t.Fatalf("optional previous version failed under nounset:\n%s", output)
	}
	if !strings.Contains(string(output), "missing required command: go") {
		t.Fatalf("validation did not reach command preflight:\n%s", output)
	}
}

func TestNativeStaplerValidationRetriesNetworkDisconnects(t *testing.T) {
	source, err := readReleaseSource("../../.github/scripts/prepare-native-network.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, validation, ok := strings.Cut(string(source), "# Validate the stapled ticket.\n")
	if !ok {
		t.Fatal("stapled ticket validation block missing")
	}
	validation, _, ok = strings.Cut(validation, "/usr/sbin/spctl --assess")
	if !ok {
		t.Fatal("Gatekeeper assessment missing")
	}
	validation = strings.ReplaceAll(validation, "/usr/bin/xcrun", `"$STAPLER_FAKE"`)
	for _, tc := range []struct {
		name  string
		mode  string
		calls int
		code  int
	}{
		{"success", "success", 1, 0},
		{"recovered disconnect", "recover", 2, 0},
		{"persistent disconnect", "network", 3, 68},
		{"invalid ticket", "invalid", 1, 68},
		{"other failure", "other", 1, 65},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			fake := filepath.Join(directory, "stapler")
			calls := filepath.Join(directory, "calls")
			const fakeScript = `#!/usr/bin/env bash
set -eu
printf 'x\n' >> "$STAPLER_CALLS"
case "$STAPLER_MODE" in
  success) exit 0 ;;
  recover) [[ $(wc -l < "$STAPLER_CALLS") -gt 1 ]] && exit 0 ;;
  invalid) echo 'Ticket validation failed'; exit 68 ;;
  other) echo 'Unexpected failure'; exit 65 ;;
esac
echo 'Error Domain=NSURLErrorDomain Code=-1005 "The network connection was lost."'
exit 68
`
			if err := os.WriteFile(fake, []byte(fakeScript), 0o700); err != nil {
				t.Fatal(err)
			}
			command := exec.Command("bash", "-c", "set -euo pipefail\ntemporary=$STAPLER_TEMP\napp=unused\nsleep() { :; }\n"+validation)
			command.Dir = directory
			command.Env = append(os.Environ(), "STAPLER_FAKE=./stapler", "STAPLER_CALLS=./calls", "STAPLER_MODE="+tc.mode, "STAPLER_TEMP=.")
			output, err := command.CombinedOutput()
			code := 0
			if err != nil {
				exit, ok := err.(*exec.ExitError)
				if !ok {
					t.Fatal(err)
				}
				code = exit.ExitCode()
			}
			if code != tc.code {
				t.Errorf("exit = %d, want %d: %s", code, tc.code, output)
			}
			recorded, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if got := bytes.Count(recorded, []byte("x\n")); got != tc.calls {
				t.Errorf("attempts = %d, want %d: %s", got, tc.calls, output)
			}
		})
	}
}
