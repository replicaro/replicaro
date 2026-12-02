package models

import "fmt"

// A vault's bandwidth limits are whole bytes per second; 0 means no limit.
// Bytes per second is Kopia's own unit, and it is exact for the Mbps values the
// form accepts (1 Mbps = 125,000 bytes per second, up to three decimals), so no
// fraction is ever stored in the profile or the database. Restic gets the value
// divided by 1024 (see engines.resticBandwidthKiB).
//
// There are two floors on purpose:
//
//   - MinimumRequestedBandwidthLimit (5 Mbps) is the lowest value the forms
//     and the API accept for a new limit. Do not lower it without a product
//     decision and new measurements: below it, opening a Kopia vault with an
//     empty cache gets slow enough to matter, because Kopia's limiter reserves
//     20 MB of download allowance for every index blob it reads.
//   - MinimumStoredBandwidthLimit (1 KiB/s) is all a saved value has to meet.
//     It is the smallest value that does not round down to 0 KiB/s for Restic,
//     which would read 0 as "no limit". Saved values are checked against this
//     looser floor only, because a refused field in a profile makes the whole
//     profile unreadable; raising the API's floor later must never make an
//     existing profile or vault row invalid.
const (
	MinimumRequestedBandwidthLimit int64 = 625_000
	// MaximumRequestedBandwidthLimit is 1,000,000 Mbps. Far above any real
	// link, and small enough that the value stays exact as a JavaScript
	// number, as Kopia's float64 and as an int on every supported platform.
	MaximumRequestedBandwidthLimit int64 = 125_000_000_000
	MinimumStoredBandwidthLimit    int64 = 1024
)

// ValidateRequestedBandwidthLimit checks a limit sent by the forms. direction
// is "upload" or "download" and only names the field in the message.
func ValidateRequestedBandwidthLimit(direction string, value int64) error {
	if value == 0 {
		return nil
	}
	if value < MinimumRequestedBandwidthLimit || value > MaximumRequestedBandwidthLimit {
		return fmt.Errorf("%s bandwidth limit must be 0 (no limit) or between %d and %d bytes per second",
			direction, MinimumRequestedBandwidthLimit, MaximumRequestedBandwidthLimit)
	}
	return nil
}

// ValidateStoredBandwidthLimit checks a limit read back from the database or a
// recovery record against the loose stored floor. A negative value fails too.
func ValidateStoredBandwidthLimit(direction string, value int64) error {
	if value != 0 && value < MinimumStoredBandwidthLimit {
		return fmt.Errorf("%s bandwidth limit must be 0 (no limit) or at least %d bytes per second",
			direction, MinimumStoredBandwidthLimit)
	}
	return nil
}
