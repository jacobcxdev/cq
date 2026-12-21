package installer

import "github.com/jacobcxdev/cq/internal/fsutil"

// fsutil reports private Windows files as 0600 after validating their DACL.
const runtimeArtifactMode = 0o600

func openRuntimeSource(source string) (fsutil.RetainedRegularFile, error) {
	fsys, err := fsutil.NewPrivateDestinationFileSystem(source)
	if err != nil {
		return nil, err
	}
	return fsys.OpenRetainedRegularFileNoFollow(source, fsutil.RetainedRegularFileExecutableDenyReplacement)
}
