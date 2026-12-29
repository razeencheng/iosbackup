package autoauth

const (
	ProtocolVersion       = 1
	HeaderProtocolVersion = "X-IOSBK-Protocol-Version"
	HeaderAuthShare       = "X-IOSBK-Auth-Share"
	AuthSharePrefix       = "v1,"
	MaxResponseBytes      = 8 << 10

	EventAuthRequest   = "auth.request"
	EventAuthConfirmed = "auth.confirmed"
	EventAuthAborted   = "auth.aborted"

	ReplayModeChallenge = "challenge"
	ReplayModeTimestamp = "timestamp"

	TLSModePinnedSPKI = "pinned_spki"
	TLSModeSystemCA   = "system_ca"
	TLSModeNone       = "none"

	TriggerTransferStarted = "transfer_started"
	TriggerBackupCompleted = "backup_completed"

	AbortReasonDeviceLocked         = "device_locked"
	AbortReasonAuthorizationTimeout = "authorization_timeout"
	AbortReasonUserStopped          = "user_stopped"
	AbortReasonBackupFailed         = "backup_failed"

	PasscodeModeNumeric4      = "numeric_4"
	PasscodeModeNumeric6      = "numeric_6"
	PasscodeModeNumericCustom = "numeric_custom"
	PasscodeModeAlphanumeric  = "alphanumeric"

	SourceAutomatic = "automatic"
	SourceManual    = "manual"
	SourceShortcut  = "shortcut"
)

type StatusDevice struct {
	DeviceIDHash string `json:"device_id_hash"`
	KeyID        string `json:"key_id"`
	PasscodeMode string `json:"passcode_mode,omitempty"`
	FuseCount    int    `json:"fuse_count"`
	FuseMax      int    `json:"fuse_max"`
	FuseLocked   bool   `json:"fuse_locked"`
}

type StatusResponse struct {
	ProtocolVersion  int            `json:"protocol_version"`
	Receiver         string         `json:"receiver"`
	FirmwareVersion  string         `json:"firmware_version,omitempty"`
	ReplayMode       string         `json:"replay_mode"`
	BLEBonded        bool           `json:"ble_bonded"`
	BLEConnected     bool           `json:"ble_connected"`
	BLEEncrypted     bool           `json:"ble_encrypted"`
	NVSHMACEncrypted bool           `json:"nvs_hmac_encrypted"`
	Devices          []StatusDevice `json:"devices"`
}

type ChallengeRequest struct {
	DeviceIDHash string `json:"device_id_hash"`
}

type ChallengeResponse struct {
	Challenge    string `json:"challenge"`
	ExpiresInSec int    `json:"expires_in_sec"`
}

type UnlockRequest struct {
	Event                   string `json:"event"`
	ProtocolVersion         int    `json:"protocol_version"`
	Challenge               string `json:"challenge,omitempty"`
	JobID                   string `json:"job_id"`
	DeviceIDHash            string `json:"device_id_hash"`
	KeyID                   string `json:"key_id"`
	TriggerMode             string `json:"trigger_mode"`
	AuthorizationTimeoutSec int    `json:"authorization_timeout_sec"`
}

type UnlockResponse struct {
	Status           string `json:"status"`
	JobID            string `json:"job_id"`
	KeystrokesSent   bool   `json:"keystrokes_sent"`
	FuseCount        int    `json:"fuse_count"`
	FuseMax          int    `json:"fuse_max"`
	ConfirmWindowSec int    `json:"confirm_window_sec"`
}

type ConfirmedRequest struct {
	Event           string `json:"event"`
	ProtocolVersion int    `json:"protocol_version"`
	Challenge       string `json:"challenge,omitempty"`
	JobID           string `json:"job_id"`
	DeviceIDHash    string `json:"device_id_hash"`
	Trigger         string `json:"trigger"`
}

type ConfirmedResponse struct {
	Status     string `json:"status"`
	FuseCount  int    `json:"fuse_count"`
	FuseLocked bool   `json:"fuse_locked"`
}

type AbortedRequest struct {
	Event           string `json:"event"`
	ProtocolVersion int    `json:"protocol_version"`
	Challenge       string `json:"challenge,omitempty"`
	JobID           string `json:"job_id"`
	DeviceIDHash    string `json:"device_id_hash"`
	Reason          string `json:"reason"`
}

type AbortedResponse struct {
	Status     string `json:"status"`
	FuseCount  int    `json:"fuse_count"`
	FuseLocked bool   `json:"fuse_locked"`
}

type ErrorResponse struct {
	ErrorCode  string `json:"error_code"`
	Message    string `json:"message,omitempty"`
	FuseCount  int    `json:"fuse_count,omitempty"`
	FuseMax    int    `json:"fuse_max,omitempty"`
	FuseLocked bool   `json:"fuse_locked,omitempty"`
}

// PairingBundle is the desensitized Step 4 bundle exported by the offline provisioner.
type PairingBundle struct {
	SchemaVersion       int    `json:"schema_version"`
	Receiver            string `json:"receiver,omitempty"`
	Endpoint            string `json:"endpoint"`
	TLSMode             string `json:"tls_mode,omitempty"`
	SPKISHA256          string `json:"spki_sha256,omitempty"`
	ReplayMode          string `json:"replay_mode,omitempty"`
	DeviceIDHash        string `json:"device_id_hash"`
	KeyID               string `json:"key_id"`
	PasscodeMode        string `json:"passcode_mode,omitempty"`
	ShareB              string `json:"share_b"`
	HMACSecret          string `json:"hmac_secret"`
	HMACSecretSecondary string `json:"hmac_secret_secondary,omitempty"`
}
