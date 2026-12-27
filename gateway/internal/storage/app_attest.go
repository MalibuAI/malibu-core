package storage

import (
	"errors"
	"time"
)

// App Attest guest chat (SPEC-006-R046, features.app_attest_guest): a
// signed-out iPhone app proves with Apple App Attest that it is a genuine app
// on genuine Apple hardware and gets a gated guest key with a small free daily
// quota on one sealed TEE model, paid for by Malibu.

var (
	// ErrAppAttestReplay: an assertion counter that is not above the stored
	// one, or a device registered twice.
	ErrAppAttestReplay = errors.New("app attest: replayed or stale proof")
	// ErrAppAttestBlocked: the operator blocked this device.
	ErrAppAttestBlocked = errors.New("app attest: device blocked")
	// ErrAppAttestLimit: a mint or new-device limit is used up; Limit names it.
	ErrAppAttestLimit = errors.New("app attest: limit reached")
	// ErrAppFreeDeviceLimit / ErrAppFreeGlobalLimit: the free message quota
	// for today is used up.
	ErrAppFreeDeviceLimit = errors.New("app free: device daily limit")
	ErrAppFreeGlobalLimit = errors.New("app free: global daily limit")
)

// AppAttestDevice is one attested App Attest key ("device"). KeyID is the
// unpadded base64url App Attest key id; PublicKey the 65-byte P-256 point.
type AppAttestDevice struct {
	KeyID           string
	PublicKey       []byte
	AppID           string
	Development     bool
	Counter         uint32
	GuestAccountID  string
	GuestKeyID      string
	LinkedAccountID string
	LinkedKeyID     string
	Blocked         bool
	CreatedAt       time.Time
	LastUsedAt      time.Time
	GuestMintedAt   time.Time
}

// AppAttestLimits are the per-UTC-day caps checked when a guest key is minted.
type AppAttestLimits struct {
	NewDevicesGlobal int
	NewDevicesPerIP  int
	MintsPerDevice   int
}

// AppAttestMint mints a guest key for a device in one transaction. A new
// device (New) is inserted with its attested public key and counter 0; an
// existing one moves its counter to Counter, which must be above the stored
// value. The device's earlier guest key is revoked. Account is used only when
// the device has no guest account yet. IPKey is an HMAC of the client address,
// never the address itself.
type AppAttestMint struct {
	Device  AppAttestDevice
	New     bool
	Counter uint32
	IPKey   string
	Day     string
	Limits  AppAttestLimits
	Account Account
	Key     APIKey
	Label   string
	Now     time.Time
}

// AppAttestMintResult reports the guest account the key was minted for and
// the guest key it replaced, if any.
type AppAttestMintResult struct {
	GuestAccountID string
	RevokedKeyID   string
}

// AppFreeLimits bound free messages per UTC day. NewDeviceGlobal caps the
// messages of devices first seen today (the new-device share of Global).
type AppFreeLimits struct {
	PerDevice       int
	Global          int
	NewDeviceGlobal int
}

// AppFreeUsage is a device's free message count for a day, with the global
// count.
type AppFreeUsage struct {
	DeviceUsed int
	GlobalUsed int
}

// AppAttestLink links a device to the signed-in account key that called the
// link route. A new device (New) is registered first with its attested key,
// under the same new-device limits as a mint; otherwise Counter must be above
// the stored assertion counter.
type AppAttestLink struct {
	Device       AppAttestDevice
	New          bool
	Counter      uint32
	AccountID    string
	AccountKeyID string
	IPKey        string
	Day          string
	Limits       AppAttestLimits
	Now          time.Time
}

// AppFreeReserve takes one free message for Day under Token, a random
// admission token the gateway makes for each free admission (never a request
// id the client sent). DeviceKeyID is the App Attest key id the message counts against. NewToday
// marks a device first seen on Day, which also counts against the new-device
// share. A second reservation under the same token is refused with
// ErrAppFreeDuplicate, so a retried call cannot take two.
type AppFreeReserve struct {
	Day         string
	Token       string
	DeviceKeyID string
	NewToday    bool
	Limits      AppFreeLimits
	Now         time.Time
}

// ErrAppFreeDuplicate: the admission token already holds a reservation.
var ErrAppFreeDuplicate = errors.New("app free: request already reserved")

// AppFreeSettle ends the reservation of Token on the Day it was made, once: a
// second call for the same token changes nothing. GiveBack
// returns the message (at most MaxGiveBacks per device per day); Reached
// marks a request that was written to tee-router, which counts in the daily
// cost row with its tokens.
type AppFreeSettle struct {
	Day              string
	Token            string
	DeviceKeyID      string
	NewToday         bool
	GiveBack         bool
	MaxGiveBacks     int
	Reached          bool
	PromptTokens     int64
	CompletionTokens int64
}

// AppFreeDay is one UTC day of the free lane for the operator summary.
type AppFreeDay struct {
	Day              string
	Requests         int64
	PromptTokens     int64
	CompletionTokens int64
	Messages         int64
	NewDeviceMsgs    int64
	NewDevices       int64
	GiveBacks        int64
}
