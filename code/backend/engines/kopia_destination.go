package engines

import "strings"

// Replicaro spells two kinds of names in a restore destination itself: the
// file name Kopia restores a selected file to, and the subfolder a selected
// folder gets when several items share one destination (both engines, see
// RestoreNames). Translate only that destination component for the target
// host; the archive selection stays exact.
func kopiaDestinationBasename(name, operatingSystem string) string {
	if operatingSystem != "windows" {
		return name
	}
	name = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, name)
	end := len(name)
	for end > 0 && (name[end-1] == '.' || name[end-1] == ' ') {
		end--
	}
	name = name[:end] + strings.Repeat("_", len(name)-end)
	stem := strings.ToUpper(strings.TrimRight(strings.SplitN(name, ".", 2)[0], " "))
	reserved := stem == "CON" || stem == "PRN" || stem == "AUX" || stem == "NUL" || stem == "CONIN$" || stem == "CONOUT$"
	if strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT") {
		suffix := stem[3:]
		reserved = len(suffix) == 1 && suffix[0] >= '1' && suffix[0] <= '9' || suffix == "¹" || suffix == "²" || suffix == "³"
	}
	if reserved {
		name = "_" + name
	}
	return name
}
