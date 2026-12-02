package engines

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// engineVersionTimeout bounds `restic version` and `kopia --version`. Neither
// command opens a vault, so a working binary answers at once; the bound only
// keeps a binary that hangs from holding up whatever asked for the engine's
// version. It is deliberately generous, and that has a cost when a binary
// does hang: AllDescriptors probes both engines one after the other under
// descriptorProbeMu, so every caller of it waits up to 20 minutes, and the
// requests that ask for an engine's descriptor with a background context (for
// example restore, File History, snapshot deletion and the connect form's
// vault check) wait up to 10 minutes each. Snapshot deletion asks twice more
// after it has taken the vault lock and can no longer be cancelled, once in
// its worker's own check and once in DeleteSnapshots, each bounded on its own,
// so there a hung binary also holds that vault's lock for up to 20 minutes.
// Tests shorten it.
var engineVersionTimeout = 10 * time.Minute

type semanticVersion struct {
	major, minor, patch int
	pre, build          string
}

func (version semanticVersion) String() string {
	return fmt.Sprintf("%d.%d.%d%s", version.major, version.minor, version.patch, version.pre)
}

var semanticVersionPattern = regexp.MustCompile(`(?i)(^|[^0-9A-Za-z])v?([0-9]+)\.([0-9]+)\.([0-9]+)(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?($|[^0-9A-Za-z])`)
var resticVersionPattern = regexp.MustCompile(`(?i)^\s*restic\s+v?([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?)(?:\s+compiled with go[0-9.]+(?:\s+on\s+\S+)?)?\s*$`)
var kopiaVersionPattern = regexp.MustCompile(`(?i)^\s*v?([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?)\s+build:\s+[^\s]+\s+from:\s+kopia/kopia\s*$`)
var kopiaLegacyVersionPattern = regexp.MustCompile(`(?i)^\s*kopia\s+v?([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?)\s*$`)

func parseSemanticVersion(output string) (semanticVersion, error) {
	matches := semanticVersionPattern.FindAllStringSubmatch(output, -1)
	if len(matches) != 1 {
		if len(matches) == 0 {
			return semanticVersion{}, fmt.Errorf("no semantic version found")
		}
		return semanticVersion{}, fmt.Errorf("ambiguous semantic version output")
	}
	match := matches[0]
	major, _ := strconv.Atoi(match[2])
	minor, _ := strconv.Atoi(match[3])
	patch, _ := strconv.Atoi(match[4])
	return semanticVersion{major: major, minor: minor, patch: patch, pre: match[5], build: match[6]}, nil
}

func semanticVersionEqual(left, right string) bool {
	a, errA := parseSemanticVersion(left)
	b, errB := parseSemanticVersion(right)
	return errA == nil && errB == nil && a.major == b.major && a.minor == b.minor && a.patch == b.patch && a.pre == b.pre
}

func parseEngineVersion(engine, output string) (semanticVersion, error) {
	var pattern *regexp.Regexp
	switch engine {
	case ResticID:
		pattern = resticVersionPattern
	case KopiaID:
		pattern = kopiaVersionPattern
	default:
		return semanticVersion{}, fmt.Errorf("version output is for the wrong engine")
	}
	trimmed := strings.TrimSpace(output)
	match := pattern.FindStringSubmatch(trimmed)
	if engine == KopiaID && len(match) != 2 {
		match = kopiaLegacyVersionPattern.FindStringSubmatch(trimmed)
	}
	if len(match) != 2 {
		return semanticVersion{}, fmt.Errorf("version output is not a verified %s form", engine)
	}
	return parseSemanticVersion(match[1])
}
