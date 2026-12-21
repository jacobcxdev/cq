package agentcontext

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInstructions(t *testing.T) {
	home, repo := tempDir(t), tempDir(t)
	write(t, home, "AGENTS.override.md", "global rule")
	write(t, home, "AGENTS.md", "excluded global")
	write(t, home, "config.toml", "excluded config")
	write(t, repo, "AGENTS.md", "root rule")
	write(t, repo, "a/AGENTS.override.md", " \n\t")
	write(t, repo, "a/AGENTS.md", "parent rule")
	write(t, repo, "a/b/AGENTS.override.md", "child rule\n\n  preserve indentation\n")
	write(t, repo, "a/b/AGENTS.md", "excluded child")
	write(t, repo, "a/b/c/AGENTS.md", "excluded descendant")
	write(t, repo, "other/AGENTS.md", "excluded sibling")
	got, err := Instructions(home, repo, filepath.Join(repo, "a/b"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "excluded") {
		t.Fatalf("included unrelated content: %q", got)
	}
	for _, rule := range []string{"global rule", "root rule", "parent rule", "child rule\n\n  preserve indentation"} {
		var ok bool
		_, got, ok = strings.Cut(got, rule)
		if !ok {
			t.Fatalf("missing or out of order %q", rule)
		}
	}
}

func TestLoadInstructions(t *testing.T) {
	home, repo := tempDir(t), tempDir(t)
	cwd := filepath.Join(repo, "nested")
	global := write(t, home, "AGENTS.override.md", "global\n")
	write(t, home, "AGENTS.md", "ignored")
	root := write(t, repo, "AGENTS.md", "root")
	write(t, cwd, "AGENTS.override.md", " \n")
	child := write(t, cwd, "AGENTS.md", "  nested\r\n")
	want := []Document{{global, "global\n"}, {root, "root"}, {child, "  nested\r\n"}}
	rules, err := LoadInstructions(home, repo, cwd)
	if err != nil || !slices.Equal(rules.Documents, want) {
		t.Fatalf("wrong selected documents or original text: %v", err)
	}
	const rendered = "Global instructions from \"AGENTS.override.md\"\nglobal\n\n\nProject instructions from \"AGENTS.md\"\nroot\n\nProject instructions from \"nested/AGENTS.md\"\n  nested\r\n"
	if rules.Text != rendered {
		t.Fatal("document selection changed the rendered rule set")
	}
	onlyHome, err := LoadInstructions(home, "", "")
	if err != nil || !slices.Equal(onlyHome.Documents, want[:1]) {
		t.Fatal("projectless scope did not select only the global override")
	}
	write(t, cwd, "AGENTS.md", "invalid\x00text")
	partial, err := LoadInstructions(home, repo, cwd)
	if err == nil || partial.Text != "" || len(partial.Documents) != 0 {
		t.Fatal("invalid document exposed partial rules")
	}
}

func TestNoInstructions(t *testing.T) {
	root := tempDir(t)
	got, err := Instructions("", root, root)
	if got != "" || err != nil {
		t.Fatalf("no instructions = %q, %v", got, err)
	}
	write(t, root, "AGENTS.md", "once")
	got, err = Instructions(root, root, root)
	if err != nil || strings.Count(got, "once") != 1 {
		t.Fatalf("same directory = %q, %v", got, err)
	}
}

func TestDescendantInstructions(t *testing.T) {
	root := tempDir(t)
	cwd := filepath.Join(root, "src")
	write(t, root, "AGENTS.md", "excluded")
	write(t, cwd, "AGENTS.md", "excluded")
	write(t, cwd, "pkg/AGENTS.md", "parent rule")
	write(t, cwd, "pkg/deep/AGENTS.override.md", "nested override")
	write(t, cwd, "pkg/deep/AGENTS.md", "excluded")
	file := write(t, cwd, "pkg/deep/x.go", "excluded target contents")
	for _, target := range []string{file, filepath.Dir(file), filepath.Join("pkg", "deep", "new.go"), filepath.Join("pkg", "deep", "future", "new.go")} {
		got, err := DescendantInstructions(root, cwd, target)
		if err != nil || !strings.Contains(got, "parent rule") || !strings.Contains(got, "nested override") || strings.Contains(got, "excluded") {
			t.Fatalf("target %q = %q, %v", target, got, err)
		}
	}
	got, err := DescendantInstructions(root, cwd, "new.go")
	if err != nil || got != "" {
		t.Fatalf("file in cwd = %q, %v", got, err)
	}
	for _, target := range []string{"", filepath.Join("..", "outside"), filepath.Join(root, "sibling"), file + string(filepath.Separator) + "child"} {
		if got, err := DescendantInstructions(root, cwd, target); err == nil || got != "" {
			t.Fatalf("accepted target %q = %q, %v", target, got, err)
		}
	}
}

func TestDescendantRequiresWorkingDirectory(t *testing.T) {
	root := tempDir(t)
	for _, cwd := range []string{write(t, root, "file", "data"), filepath.Join(root, "missing")} {
		for _, target := range []string{".", "new.go", filepath.Join("pkg", "new.go")} {
			if got, err := DescendantInstructions(root, cwd, target); got != "" || err == nil {
				t.Fatalf("accepted non-directory %q for %q", cwd, target)
			}
		}
	}
}

func TestInvalidInstructions(t *testing.T) {
	home, root := tempDir(t), tempDir(t)
	write(t, home, "AGENTS.md", "global")
	for _, cwd := range []string{"", "relative", home, filepath.Join(root, "missing")} {
		if got, err := Instructions(home, root, cwd); got != "" || err == nil {
			t.Fatalf("accepted cwd %q = %q, %v", cwd, got, err)
		}
	}
	write(t, root, "AGENTS.md", strings.Repeat("a", 32<<10))
	if got, err := Instructions(home, root, root); err != nil || !strings.Contains(got, "global") {
		t.Fatalf("exact budget: %v", err)
	}
	for _, content := range []string{"b", "secret\x00value", "secret\xff"} {
		write(t, root, "src/AGENTS.md", content)
		if content != "b" {
			write(t, root, "AGENTS.md", "small")
		}
		got, err := Instructions(home, root, filepath.Join(root, "src"))
		if err == nil || got != "" || strings.Contains(err.Error(), "secret") {
			t.Fatalf("expected explicit error without partial rules, got %d bytes, %v", len(got), err)
		}
	}
}

func TestExplicitSkillOnly(t *testing.T) {
	root := tempDir(t)
	const skill = "---\nname: selected\n---\nDo this.\n"
	path := write(t, root, "selected/SKILL.md", skill)
	other := write(t, root, "other/SKILL.md", "not selected")
	config := write(t, root, "selected/config.toml", "unrelated")
	if got, err := Skill(path, []string{path}); err != nil || got != skill {
		t.Fatalf("skill = %q, %v", got, err)
	}
	for _, bad := range []string{config, other, "", "SKILL.md"} {
		if got, err := Skill(bad, []string{path, config, "SKILL.md"}); got != "" || err == nil {
			t.Fatalf("unexpected skill %q = %q, %v", bad, got, err)
		}
	}
	missing := filepath.Join(root, "missing", "SKILL.md")
	if got, err := Skill(missing, []string{missing}); got != "" || err == nil {
		t.Fatalf("missing skill = %q, %v", got, err)
	}
	for _, content := range []string{" \n", strings.Repeat("s", 256<<10+1)} {
		write(t, root, "selected/SKILL.md", content)
		if got, err := Skill(path, []string{path}); got != "" || err == nil {
			t.Fatalf("invalid skill = %d bytes, %v", len(got), err)
		}
	}
}

func TestRejectSymlinks(t *testing.T) {
	root, outside := tempDir(t), tempDir(t)
	secret := write(t, outside, "AGENTS.md", "outside")
	if err := os.Symlink(secret, filepath.Join(root, "AGENTS.md")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	if got, err := Instructions("", root, root); err == nil || got != "" {
		t.Fatalf("linked document = %q, %v", got, err)
	}
	link := filepath.Join(root, "linked")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if got, err := DescendantInstructions(root, root, filepath.Join(link, "file.go")); err == nil || got != "" {
		t.Fatalf("linked directory = %q, %v", got, err)
	}
	write(t, outside, "SKILL.md", "outside")
	skill := filepath.Join(link, "SKILL.md")
	if got, err := Skill(skill, []string{skill}); err == nil || got != "" {
		t.Fatalf("linked skill directory = %q, %v", got, err)
	}
	if got, err := Skill(skill, []string{skill, filepath.Join(outside, "SKILL.md")}); got != "outside" || err != nil {
		t.Fatalf("explicitly enabled skill alias = %q, %v", got, err)
	}
	skill = filepath.Join(root, "SKILL.md")
	if err := os.Symlink(secret, skill); err != nil {
		t.Fatal(err)
	}
	if got, err := Skill(skill, []string{skill}); err == nil || got != "" {
		t.Fatalf("linked skill file = %q, %v", got, err)
	}
}

func TestSelectedInstructionBudget(t *testing.T) {
	root := tempDir(t)
	child := filepath.Join(root, "src")
	write(t, root, "AGENTS.md", "abcπ")
	write(t, child, "AGENTS.md", "z")
	include := func(string) bool { return true }
	check := func(limit int, want string) {
		t.Helper()
		set, err := LoadSelectedInstructions("", root, child, include, &limit)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		for _, d := range set.Documents {
			got += d.Text
		}
		if got != want {
			t.Errorf("budget %d produced %d bytes, want %d", limit, len(got), len(want))
		}
	}
	for limit, want := range map[int]string{0: "", 4: "abc", 5: "abcπ", 6: "abcπz"} {
		check(limit, want)
	}
	large := strings.Repeat("a", 150<<10) + "π"
	write(t, root, "AGENTS.md", large)
	check(len(large), large)
	check(len(large)+1, large+"z")
	check(math.MaxInt, large+"z")
	write(t, root, "AGENTS.md", "ab\xffcde")
	limit := 4
	if set, err := LoadSelectedInstructions("", root, child, include, &limit); err == nil || set.Text != "" {
		t.Fatal("accepted malformed text inside the budget")
	}
}
