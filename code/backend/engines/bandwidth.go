package engines

import (
	"context"
	"fmt"
	"strconv"

	"github.com/local/replicaro/command"
	"github.com/local/replicaro/models"
)

// A vault's bandwidth limits are passed to the selected engine's own limiter
// and nothing else: Replicaro does not shape, measure or schedule traffic, and
// the two engines limit differently (Kopia lets a first burst through, for
// one). Pinned rclone's own commands (sidecar, profiles, Vault Size, Kopia
// password-change blobs) never get a limit.

// resticBandwidthKiB converts a limit in bytes per second to the whole KiB/s
// Restic's --limit-upload and --limit-download take, rounded down so the
// engine never goes faster than asked. Restic reads 0 as "no limit", so a
// positive limit that would round down to 0 is refused here instead of being
// passed: the saved value's floor (models.MinimumStoredBandwidthLimit) rules
// it out, and this keeps a bad value from ever silently turning into
// "unlimited".
func resticBandwidthKiB(direction string, bytesPerSecond int64) (int64, error) {
	if err := models.ValidateStoredBandwidthLimit(direction, bytesPerSecond); err != nil {
		return 0, err
	}
	kib := bytesPerSecond / 1024
	if bytesPerSecond != 0 && kib < 1 {
		return 0, fmt.Errorf("%s bandwidth limit is below 1 KiB/s", direction)
	}
	return kib, nil
}

// resticBandwidthArgs returns Restic's global limit flags for every
// repository-backed command. They are global flags, so they also apply when
// Restic reaches the storage through its rclone backend; nothing is passed to
// rclone itself. No flag is passed for an unlimited direction.
func resticBandwidthArgs(repo models.Repository) ([]string, error) {
	var args []string
	for _, limit := range []struct {
		direction, flag string
		value           int64
	}{
		{"upload", "--limit-upload", repo.UploadLimitBytesPerSecond},
		{"download", "--limit-download", repo.DownloadLimitBytesPerSecond},
	} {
		kib, err := resticBandwidthKiB(limit.direction, limit.value)
		if err != nil {
			return nil, err
		}
		if kib > 0 {
			args = append(args, limit.flag, strconv.FormatInt(kib, 10))
		}
	}
	return args, nil
}

// kopiaSpeedArgs returns the speed flags for `repository create` and
// `repository connect`. Kopia stores them with the storage settings in the
// repository.config it writes, so every later command on that file is limited.
// Every place where Replicaro has Kopia write a repository.config (create,
// connect, the automatic connect when the file is missing, and the reconnect
// into a staged file) builds its arguments in kopiaStorageArgs, which adds
// these. A plain connect writes a file without any limit, so leaving the flags
// out there would silently drop the vault's limit.
func kopiaSpeedArgs(repo models.Repository) ([]string, error) {
	var args []string
	for _, limit := range []struct {
		direction, flag string
		value           int64
	}{
		{"upload", "--max-upload-speed", repo.UploadLimitBytesPerSecond},
		{"download", "--max-download-speed", repo.DownloadLimitBytesPerSecond},
	} {
		if err := models.ValidateStoredBandwidthLimit(limit.direction, limit.value); err != nil {
			return nil, err
		}
		if limit.value > 0 {
			args = append(args, limit.flag+"="+strconv.FormatInt(limit.value, 10))
		}
	}
	return args, nil
}

// kopiaThrottleSetArgs returns native `repository throttle set` for both
// directions, "unlimited" for one without a limit, so the command always
// states the whole intent and a cleared limit really clears it.
func kopiaThrottleSetArgs(repo models.Repository) ([]string, error) {
	args := []string{"repository", "throttle", "set"}
	for _, limit := range []struct {
		direction, flag string
		value           int64
	}{
		{"upload", "--upload-bytes-per-second", repo.UploadLimitBytesPerSecond},
		{"download", "--download-bytes-per-second", repo.DownloadLimitBytesPerSecond},
	} {
		if err := models.ValidateStoredBandwidthLimit(limit.direction, limit.value); err != nil {
			return nil, err
		}
		value := "unlimited"
		if limit.value > 0 {
			value = strconv.FormatInt(limit.value, 10)
		}
		args = append(args, limit.flag+"="+value)
	}
	return args, nil
}

// SetKopiaBandwidthLimits runs native `kopia repository throttle set` with
// repo's limits against the vault's own repository.config. It is only for
// saving a changed limit on a vault that is already connected: create and
// connect pass the limits as speed flags instead (kopiaSpeedArgs). Kopia
// writes a separate throttlingLimits entry that takes precedence over the
// speed flags stored at create or connect; Replicaro never edits the file
// itself. Kopia opens the repository to do this. When the vault's path is gone
// the command fails and writes nothing, but a share that answers and then
// hangs can make Kopia wait, and the command has no time limit. That is why
// the caller runs the vault check first; a share that starts hanging after
// that check has passed can still hold the command, as it can Kopia's own
// password command.
//
// The caller holds the vault lock, has checked the vault under it, and has
// checked that no reconnect is pending: a reconnect records the SHA-256 of
// this file and checks it again before it activates and cleans up.
func SetKopiaBandwidthLimits(ctx context.Context, engine Engine, repo models.Repository) (string, error) {
	target, err := concreteKopiaEngine(engine)
	if err != nil {
		return "", err
	}
	args, err := kopiaThrottleSetArgs(repo)
	if err != nil {
		return "", kopiaPreparationFailure(err)
	}
	return target.repoRun(ctx, repo, args, command.NoTotalDeadline)
}
