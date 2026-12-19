package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/provider"
	geminiprov "github.com/jacobcxdev/cq/internal/provider/gemini"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func runGeminiCommand(ctx context.Context, command string, jsonOutput bool) error {
	roots, err := userdirs.Default()
	if err != nil {
		return fmt.Errorf("resolve CQ directories: %w", err)
	}
	fsys := fsutil.OSFileSystem{}
	if command == "gemini accounts" {
		disconnected, err := geminiprov.Disconnected(fsys, roots.Config)
		if err != nil {
			return err
		}
		accounts := []provider.Account{}
		if !disconnected {
			gemini := geminiprov.New()
			discovered, err := gemini.Accounts(ctx)
			if err != nil {
				return err
			}
			accounts = append(accounts, discovered...)
		}
		if jsonOutput {
			return json.NewEncoder(os.Stdout).Encode(accounts)
		}
		if len(accounts) == 0 {
			fmt.Println("No Gemini account connected to CQ.")
		} else {
			fmt.Fprintln(os.Stdout, accounts[0].Label)
		}
		return nil
	}

	disconnected := command == "gemini remove"
	state := "connected"
	if disconnected {
		state = "disconnected"
	}
	if err := fsutil.SecureAtomicWrite(fsys, filepath.Join(roots.Config, geminiprov.ConnectionFile), []byte(state+"\n")); err != nil {
		return fmt.Errorf("save CQ Gemini account setting: %w", err)
	}
	invalidateProviderCache(provider.Gemini)
	if jsonOutput {
		return json.NewEncoder(os.Stdout).Encode(struct {
			Connected bool `json:"connected"`
		}{Connected: !disconnected})
	}
	if disconnected {
		fmt.Println("Disconnected the Antigravity account from CQ.")
	} else {
		fmt.Println("Enabled Antigravity account discovery in CQ.")
	}
	return nil
}
