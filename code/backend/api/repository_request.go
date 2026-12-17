package api

import (
	"github.com/local/replicaro/models"
)

// validateRequestedBandwidthLimits refuses a bandwidth limit the forms would
// not send: below 5 Mbps (other than 0 for no limit), above the upper
// bound, or negative. This is stricter than what a saved profile has to meet
// (see models.MinimumStoredBandwidthLimit), on purpose: the API floor is a
// product choice that may change, while a saved value must stay readable.
func validateRequestedBandwidthLimits(upload, download int64) error {
	if err := models.ValidateRequestedBandwidthLimit("upload", upload); err != nil {
		return err
	}
	return models.ValidateRequestedBandwidthLimit("download", download)
}

type CreateRepositoryRequest struct {
	CreationIntentID     string                    `json:"creationIntentId,omitempty"`
	Engine               string                    `json:"engine"`
	Name                 string                    `json:"name"`
	Connector            string                    `json:"connector"`
	ColdStorage          bool                      `json:"coldStorage"`
	ArchiveWriteClass    string                    `json:"archiveWriteClass,omitempty"`
	Location             string                    `json:"location"`
	Description          string                    `json:"description"`
	Password             string                    `json:"password"`
	PasswordConfirmation string                    `json:"passwordConfirmation"`
	Options              map[string]string         `json:"options"`
	RcloneAuthSessionID  string                    `json:"rcloneAuthSessionId,omitempty"`
	CheckSchedule        string                    `json:"checkSchedule"`
	MaintenanceSchedule  string                    `json:"maintenanceSchedule"`
	ConcurrencyMode      string                    `json:"concurrencyMode"`
	ObjectLock           models.ObjectLockSettings `json:"objectLock"`
	// ECCOverheadPercent is the requested Kopia error correction overhead; 0
	// (or the field left out) means off.
	ECCOverheadPercent int `json:"eccOverheadPercent,omitempty"`
	// The bandwidth limits, in whole bytes per second; 0 (or the field left
	// out) means no limit. See validateRequestedBandwidthLimits.
	UploadLimitBytesPerSecond   int64 `json:"uploadLimitBytesPerSecond,omitempty"`
	DownloadLimitBytesPerSecond int64 `json:"downloadLimitBytesPerSecond,omitempty"`
}

type RepositoryScheduleRequest struct {
	RepositoryID           string                     `json:"repositoryId"`
	CheckSchedule          string                     `json:"checkSchedule"`
	MaintenanceSchedule    string                     `json:"maintenanceSchedule"`
	ConcurrencyMode        string                     `json:"concurrencyMode"`
	ObjectLock             *models.ObjectLockSettings `json:"objectLock,omitempty"`
	AutoUnlock             *bool                      `json:"autoUnlock,omitempty"`
	ProfilePreferencesOnly bool                       `json:"profilePreferencesOnly,omitempty"`
	// The vault's bandwidth limits on this computer, in whole bytes per
	// second. 0 clears a limit; a field left out (or null) keeps the saved
	// limit, like AutoUnlock and ObjectLock above. That way a save from a page
	// that doesn't send the fields, an older one for instance, can't silently
	// drop a limit set when the vault was created or connected.
	UploadLimitBytesPerSecond   *int64 `json:"uploadLimitBytesPerSecond,omitempty"`
	DownloadLimitBytesPerSecond *int64 `json:"downloadLimitBytesPerSecond,omitempty"`
}

// RestoreRequest and RestoreSelectionRequest deliberately have no operationId
// field: the server generates the ID and returns it with 202. A client that
// sends one (an old page, for example) is refused as an unknown field rather
// than having it silently ignored and then looking up an operation that never
// existed. Do not add the field back.
type RestoreRequest struct {
	RepositoryID     string                   `json:"repositoryId"`
	SnapshotID       string                   `json:"snapshotId"`
	Content          *RestoreContentReference `json:"content,omitempty"`
	Path             string                   `json:"path"`
	NativeRootID     string                   `json:"nativeRootId,omitempty"`
	TargetPath       string                   `json:"targetPath"`
	ConflictMode     string                   `json:"conflictMode"`
	OriginalLocation bool                     `json:"originalLocation"`
}

type RestoreContentReference struct {
	Kind       string `json:"kind"`
	SnapshotID string `json:"snapshotId,omitempty"`
}

type RestoreSelectionItem struct {
	SnapshotID   string                   `json:"snapshotId"`
	Content      *RestoreContentReference `json:"content,omitempty"`
	Path         string                   `json:"path"`
	NativeRootID string                   `json:"nativeRootId,omitempty"`
	// TargetPath is this item's own destination folder. A request gives one to
	// every item (the request's TargetPath is then unused) or to none.
	TargetPath string `json:"targetPath,omitempty"`
	// fileRoot is never decoded from a request. restoreSelection sets it to
	// the item's native root when it has confirmed that an empty-path item is
	// a version of a single-file source.
	fileRoot *models.SnapshotSourceRoot
}

type RestoreSelectionRequest struct {
	RepositoryID string                 `json:"repositoryId"`
	TargetPath   string                 `json:"targetPath"`
	Items        []RestoreSelectionItem `json:"items"`
	ConflictMode string                 `json:"conflictMode"`
}

type RestoreSelectionItemResult struct {
	SnapshotID string `json:"snapshotId"`
	Path       string `json:"path"`
	// TargetPath repeats the item's own destination folder, if it had one.
	TargetPath string `json:"targetPath,omitempty"`
	// DestinationRelative is where the item lands below its destination folder
	// (slash-separated). Empty for a folder whose contents go directly into it,
	// and for an item that wasn't passed to the engine. An item whose restore
	// was cancelled or failed has it too: there it says where the item was going,
	// not that anything was written.
	DestinationRelative string `json:"destinationRelative,omitempty"`
	Domain              string `json:"domain"`
	Status              string `json:"status"`
	Output              string `json:"output,omitempty"`
	Error               string `json:"error,omitempty"`
	NativeStatus        string `json:"nativeStatus,omitempty"`
	NativeOutput        string `json:"nativeOutput,omitempty"`
	NativeError         string `json:"nativeError,omitempty"`
	OrchestrationStatus string `json:"orchestrationStatus,omitempty"`
	OrchestrationError  string `json:"orchestrationError,omitempty"`
}

type AdHocBackupRequest struct {
	RepositoryID string `json:"repositoryId"`
	Source       string `json:"source"`
}
