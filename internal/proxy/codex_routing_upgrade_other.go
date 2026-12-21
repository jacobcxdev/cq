//go:build !windows

package proxy

func loadActiveCodexRoutingJournal(dir string) (codexRoutingJournal, bool, error) {
	return loadCodexRoutingJournalIfPresent(dir)
}
