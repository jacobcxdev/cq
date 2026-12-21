package proxy

import "testing"

func openReleaseStoreFixture(_ *testing.T, root string) (*releaseCanonicalStoresV1, error) {
	return openReleaseCanonicalStoresV1(root)
}

func verifyReleaseFixture(root string, graph ReleaseGraphV1) error {
	return verifyReleaseBundleDirectoryStructureV1(root, graph)
}
