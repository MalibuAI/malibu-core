package handoff

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// methodFinished says that no answer of the caller runs any more.
const methodFinished = "Finished"

// maxCallBytes bounds one call and one result.
const maxCallBytes = 32 << 20

// SellerWrites are the writes that an answer from a seller's offer makes to
// the seller marketplace.
type SellerWrites interface {
	SellerSpend(ctx context.Context, offerID, keyFingerprint string, credits int64) error
	SellerSuccess(ctx context.Context, offerID string) error
	SellerFailure(ctx context.Context, offerID string, statusCode int, reason string) error
}

type wireCall struct {
	// ID is the same when a call is sent again.
	ID string `json:"id"`
	// Owner is the caller's name on the reservations it admits.
	Owner string `json:"owner"`
	// Database is the identity of the caller's database, without its
	// generation. The peer must serve the same one.
	Database string `json:"database"`
	// Contract of the caller: arguments of another shape could lose a field.
	Contract string            `json:"contract"`
	Method   string            `json:"method"`
	Args     []json.RawMessage `json:"args"`
}

type wireResult struct {
	Results []json.RawMessage `json:"results,omitempty"`
	Error   *wireError        `json:"error,omitempty"`
}

// wireError keeps what callers look at: the text, and which known errors
// errors.Is finds.
type wireError struct {
	Message string   `json:"message"`
	Is      []string `json:"is,omitempty"`
}

// sentinels are the errors that callers of the store compare with. The text
// is the name on the wire; TestSentinelsAreComplete finds a missing one.
var sentinels = func() map[string]error {
	out := make(map[string]error)
	for _, err := range []error{
		sql.ErrNoRows, sql.ErrTxDone, context.Canceled, context.DeadlineExceeded, io.EOF,
		storage.ErrNotFound, storage.ErrBadCursor, storage.ErrQuotaExceeded,
		storage.ErrReservationExists, storage.ErrReservationNotFound, storage.ErrReservationTerminal,
		storage.ErrRateLimit, storage.ErrOAuthStateCap, storage.ErrRequestIDAlreadySettled,
		storage.ErrDeviceAuthCapacity, storage.ErrDeviceAuthSubnetCapacity, storage.ErrDeviceUserCodeTaken,
		storage.ErrDeviceKeyLimit, storage.ErrUsageEventConflict, storage.ErrExplorerAmbiguousRequestID,
		storage.ErrWalletChallengeConsumed, storage.ErrWalletChallengeExpired, storage.ErrWalletChallengeMismatch,
		storage.ErrWalletIdentityConflict, storage.ErrWalletSessionCapExceeded, storage.ErrWalletSessionActiveCap,
		storage.ErrWalletSessionInactive, storage.ErrWalletSessionModelDenied, storage.ErrWalletSessionPerRequestCap,
		storage.ErrWalletSessionReplayDuplicate, storage.ErrWalletSessionReplayMismatch,
		storage.ErrWalletSessionReplayCapacity, storage.ErrWalletSessionDispatchFence, storage.ErrRelayBlindReplay,
		storage.ErrEmailAccountExists, storage.ErrSupportOpenLimitReached, storage.ErrSupportMessageLimitReached,
		storage.ErrSupportTicketClosed, storage.ErrSupportHumanTakeover, storage.ErrSupportVisitorCapacity,
		storage.ErrSupportDraftNotPending, storage.ErrSupportDraftLimitReached,
		storage.ErrAccountBlocked, storage.ErrWalletCapacityClosed, storage.ErrVideoUpstreamTaken,
		storage.ErrAppAttestReplay, storage.ErrAppAttestBlocked, storage.ErrAppAttestLimit,
		storage.ErrAppFreeDeviceLimit, storage.ErrAppFreeGlobalLimit, storage.ErrAppFreeDuplicate,
	} {
		out[err.Error()] = err
	}
	return out
}()

func toWireError(err error) *wireError {
	if err == nil {
		return nil
	}
	w := &wireError{Message: err.Error()}
	for name, known := range sentinels {
		if errors.Is(err, known) {
			w.Is = append(w.Is, name)
		}
	}
	sort.Strings(w.Is)
	return w
}

// remoteError is an error that the store of the peer returned.
type remoteError struct {
	message string
	is      []error
}

func (e *remoteError) Error() string   { return e.message }
func (e *remoteError) Unwrap() []error { return e.is }

func (w *wireError) err() error {
	if w == nil {
		return nil
	}
	if len(w.Is) == 1 && w.Is[0] == w.Message {
		if known := sentinels[w.Message]; known != nil {
			return known // some callers compare with ==
		}
	}
	e := &remoteError{message: w.Message}
	for _, name := range w.Is {
		if known := sentinels[name]; known != nil {
			e.is = append(e.is, known)
		}
	}
	return e
}

var (
	answersType = reflect.TypeFor[Answers]()
	sellerType  = reflect.TypeFor[SellerWrites]()
	contextType = reflect.TypeFor[context.Context]()
	timeType    = reflect.TypeFor[time.Time]()
)

// Contract names all calls and the shape of everything they carry. Answers are
// handed over only between two gateways with the same one: anything else could
// lose a field without a word.
var Contract = contractHash(answersType, sellerType)

func contractHash(types ...reflect.Type) string {
	sum := sha256.Sum256([]byte(contractSpec(types...)))
	return hex.EncodeToString(sum[:])
}

func contractSpec(types ...reflect.Type) string {
	var b strings.Builder
	fmt.Fprintln(&b, "malibu gateway answers v1")
	for _, t := range types {
		for i := range t.NumMethod() {
			m := t.Method(i)
			fmt.Fprintln(&b, m.Name)
			for j := range m.Type.NumIn() {
				writeShape(&b, m.Type.In(j), 0)
			}
			fmt.Fprintln(&b, "->")
			for j := range m.Type.NumOut() {
				writeShape(&b, m.Type.Out(j), 0)
			}
		}
	}
	names := make([]string, 0, len(sentinels))
	for name := range sentinels {
		names = append(names, name)
	}
	sort.Strings(names)
	fmt.Fprintln(&b, names)
	return b.String()
}

func writeShape(w io.Writer, t reflect.Type, depth int) {
	fmt.Fprintf(w, "%d %s %s\n", depth, t.Kind(), t)
	if t == timeType || t == contextType || depth > 16 {
		return
	}
	switch t.Kind() {
	case reflect.Struct:
		for i := range t.NumField() {
			f := t.Field(i)
			fmt.Fprintf(w, "%d .%s %q\n", depth, f.Name, f.Tag.Get("json"))
			writeShape(w, f.Type, depth+1)
		}
	case reflect.Map:
		writeShape(w, t.Key(), depth+1)
		writeShape(w, t.Elem(), depth+1)
	case reflect.Slice, reflect.Array, reflect.Pointer:
		writeShape(w, t.Elem(), depth+1)
	}
}
