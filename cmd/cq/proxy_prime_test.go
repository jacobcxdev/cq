package main

import "testing"

func (f proxyConfigFixture) runPrime(args []string) error {
	return runProxyPrimeWithConfig(args, f.load, f.save)
}

func TestProxyPrimeEnableDisable(t *testing.T) {
	f := newProxyConfigFixture(t)
	if err := f.runPrime([]string{"enable"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := f.load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.CodexWindowPriming.Enabled {
		t.Fatal("priming not enabled")
	}
	if err := f.runPrime([]string{"disable"}); err != nil {
		t.Fatal(err)
	}
	cfg, err = f.load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CodexWindowPriming.Enabled {
		t.Fatal("priming not disabled")
	}
}

func TestProxyPrimeStatusDoesNotChangeConfig(t *testing.T) {
	f := newProxyConfigFixture(t)
	cfg, err := f.load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.CodexWindowPriming.ModelOverrides = map[string]string{"codex_spark": "gpt-5.3-codex-spark"}
	if err := f.save(cfg); err != nil {
		t.Fatal(err)
	}
	if err := f.runPrime([]string{"status"}); err != nil {
		t.Fatal(err)
	}
	loaded, err := f.load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.CodexWindowPriming.Enabled || loaded.CodexWindowPriming.ModelOverrides["codex_spark"] != "gpt-5.3-codex-spark" {
		t.Fatalf("status changed config: %+v", loaded.CodexWindowPriming)
	}
}

func TestProxyPrimeRejectsUnknownCommand(t *testing.T) {
	f := newProxyConfigFixture(t)
	if err := f.runPrime([]string{"now"}); err == nil {
		t.Fatal("unknown prime command accepted")
	}
}

func TestProxyPrimeSubcommandHelp(t *testing.T) {
	f := newProxyConfigFixture(t)
	for _, command := range []string{"status", "enable", "disable"} {
		if err := f.runPrime([]string{command, "--help"}); err != nil {
			t.Fatalf("%s help: %v", command, err)
		}
	}
}
