package dots

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var storeUpdateRestart = regexp.MustCompile(`^--codex-update-attempt=[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func desktopUpdateReplacement(previousVersion, nextVersion string, arguments []string) bool {
	if len(arguments) != 1 || !storeUpdateRestart.MatchString(arguments[0]) {
		return false
	}
	previous, previousOK := desktopUpdateVersion(previousVersion)
	next, nextOK := desktopUpdateVersion(nextVersion)
	return previousOK && nextOK && slices.Compare(next[:], previous[:]) > 0
}

func desktopUpdateVersion(version string) ([4]uint64, bool) {
	var parsed [4]uint64
	parts := strings.Split(version, ".")
	if len(parts) != len(parsed) {
		return parsed, false
	}
	for i, part := range parts {
		value, err := strconv.ParseUint(part, 10, 16)
		if err != nil {
			return parsed, false
		}
		parsed[i] = value
	}
	return parsed, true
}
