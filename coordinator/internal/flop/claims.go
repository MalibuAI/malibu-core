package flop

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/augstar/macprovider-ss58"
)

var (
	displayHandleRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{2,23}$`)
	xHandleRe       = regexp.MustCompile(`^[A-Za-z0-9_]{1,15}$`)
)

var reservedDisplayHandles = map[string]struct{}{
	"admin":         {},
	"administrator": {},
	"mod":           {},
	"moderator":     {},
	"staff":         {},
	"support":       {},
	"system":        {},
	"official":      {},
	"malibu":        {},
	"flop":          {},
	"firstset":      {},
	"tensormesh":    {},
	"coordinator":   {},
	"gateway":       {},
	"genesis":       {},
	"pioneer":       {},
	"leaderboard":   {},
	"api":           {},
	"root":          {},
	"null":          {},
	"undefined":     {},
}

// ValidateDisplayHandle validates an opt-in leaderboard display handle:
// empty or 3-24 chars matching ^[a-zA-Z0-9][a-zA-Z0-9._-]{2,23}$, disallowing
// reserved words and "node-*" / "flop-*" prefixes.
func ValidateDisplayHandle(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if !displayHandleRe.MatchString(s) {
		return "", fmt.Errorf("%w: display_handle must be 3-24 chars matching ^[a-zA-Z0-9][a-zA-Z0-9._-]{2,23}$", ErrInvalidInput)
	}
	lower := strings.ToLower(s)
	if _, reserved := reservedDisplayHandles[lower]; reserved {
		return "", fmt.Errorf("%w: display_handle is reserved", ErrInvalidInput)
	}
	if strings.HasPrefix(lower, "node-") || strings.HasPrefix(lower, "flop-") {
		return "", fmt.Errorf("%w: display_handle cannot use reserved node-/flop- prefix", ErrInvalidInput)
	}
	return s, nil
}

// ValidateXHandle normalizes an opt-in X/Twitter handle by stripping a leading '@'
// and enforcing ^[A-Za-z0-9_]{1,15}$.
func ValidateXHandle(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "@")
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if !xHandleRe.MatchString(s) {
		return "", fmt.Errorf("%w: x_handle must match ^[A-Za-z0-9_]{1,15}$", ErrInvalidInput)
	}
	return s, nil
}

func hashNonce(nonce string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(nonce)))
	return hex.EncodeToString(sum[:])
}

func decodeSignatureHex(sigHex string) ([]byte, error) {
	s := strings.TrimSpace(sigHex)
	s = strings.TrimPrefix(s, "0x")
	s = strings.TrimPrefix(s, "0X")
	raw, err := hex.DecodeString(s)
	if err != nil || len(raw) != 64 {
		return nil, ErrInvalidSignature
	}
	return raw, nil
}

// IssueChallenge creates a 10-minute sr25519 signing challenge for claim, opt-out, or re-enroll.
func (s *Service) IssueChallenge(ctx context.Context, req ChallengeRequest, accountID string, ghID int64) (ChallengeResponse, error) {
	action := strings.TrimSpace(req.Action)
	if action == "" {
		action = ActionClaim
	}
	switch action {
	case ActionClaim:
		if strings.TrimSpace(accountID) == "" || ghID <= 0 {
			return ChallengeResponse{}, fmt.Errorf("%w: authenticated account and GitHub identity required", ErrForbidden)
		}
	case ActionOptOut, ActionReenroll:
	default:
		return ChallengeResponse{}, fmt.Errorf("%w: unsupported challenge action %q", ErrInvalidInput, action)
	}

	ss58Addr := strings.TrimSpace(req.SS58Address)
	_, pub, err := ss58.DecodeSS58(ss58Addr)
	if err != nil {
		return ChallengeResponse{}, fmt.Errorf("%w: invalid ss58_address: %v", ErrInvalidInput, err)
	}
	pubHex := ss58.CanonicalPubkeyHex(pub)

	var rnd [24]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return ChallengeResponse{}, fmt.Errorf("generate nonce: %w", err)
	}
	nonce := hex.EncodeToString(rnd[:])
	nonceHash := hashNonce(nonce)

	now := s.now().UTC()
	expiresAt := now.Add(ChallengeTTL)
	msg := fmt.Sprintf("%s\nminer=%s\nnonce=%s\nexpires_at=%s", action, ss58Addr, nonce, expiresAt.Format(time.RFC3339))

	if err := s.store.SaveChallenge(ctx, ChallengeRecord{
		NonceHash:    nonceHash,
		Action:       action,
		PubkeyHex:    pubHex,
		SS58Address:  ss58Addr,
		AccountID:    strings.TrimSpace(accountID),
		GitHubUserID: ghID,
		Message:      msg,
		ExpiresAt:    expiresAt,
	}); err != nil {
		return ChallengeResponse{}, err
	}

	return ChallengeResponse{
		Nonce:       nonce,
		Action:      action,
		SS58Address: ss58Addr,
		PubkeyHex:   pubHex,
		Message:     msg,
		ExpiresAt:   expiresAt.Format(time.RFC3339),
	}, nil
}

// ClaimMiner verifies the sr25519 claim signature and binds the miner to (accountID, ghID).
func (s *Service) ClaimMiner(ctx context.Context, req ClaimRequest, accountID string, ghID int64) (MinerClaimRecord, error) {
	if strings.TrimSpace(accountID) == "" || ghID <= 0 {
		return MinerClaimRecord{}, fmt.Errorf("%w: authenticated account and GitHub identity required", ErrForbidden)
	}
	ss58Addr := strings.TrimSpace(req.SS58Address)
	_, pub, err := ss58.DecodeSS58(ss58Addr)
	if err != nil {
		return MinerClaimRecord{}, fmt.Errorf("%w: invalid ss58_address: %v", ErrInvalidInput, err)
	}
	pubHex := ss58.CanonicalPubkeyHex(pub)
	if strings.TrimSpace(req.Nonce) == "" {
		return MinerClaimRecord{}, fmt.Errorf("%w: nonce is required", ErrInvalidInput)
	}
	displayHandle, err := ValidateDisplayHandle(req.DisplayHandle)
	if err != nil {
		return MinerClaimRecord{}, err
	}
	xHandle, err := ValidateXHandle(req.XHandle)
	if err != nil {
		return MinerClaimRecord{}, err
	}

	rec, err := s.store.ClaimMiner(ctx, hashNonce(req.Nonce), pubHex, ss58Addr, strings.TrimSpace(accountID), ghID, strings.TrimSpace(req.Signature), displayHandle, xHandle, s.now().UTC())
	if err != nil {
		return MinerClaimRecord{}, err
	}
	return rec, nil
}

// OptOutOrReenroll processes a signed sr25519 opt-out or re-enroll request.
func (s *Service) OptOutOrReenroll(ctx context.Context, req OptOutRequest) (string, error) {
	action := strings.TrimSpace(req.Action)
	if action == "" {
		action = ActionOptOut
	}
	if action != ActionOptOut && action != ActionReenroll {
		return "", fmt.Errorf("%w: unsupported action %q", ErrInvalidInput, action)
	}
	ss58Addr := strings.TrimSpace(req.SS58Address)
	_, pub, err := ss58.DecodeSS58(ss58Addr)
	if err != nil {
		return "", fmt.Errorf("%w: invalid ss58_address: %v", ErrInvalidInput, err)
	}
	pubHex := ss58.CanonicalPubkeyHex(pub)
	if strings.TrimSpace(req.Nonce) == "" {
		return "", fmt.Errorf("%w: nonce is required", ErrInvalidInput)
	}
	now := s.now().UTC()
	if action == ActionOptOut {
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		if err := s.store.OptOutMiner(ctx, hashNonce(req.Nonce), pubHex, ss58Addr, strings.TrimSpace(req.Signature), now); err != nil {
			return "", err
		}
		// Immediately mark opted-out in live routing weights and evict from cached snapshot.
		// Lock order: stateMu (held above) -> s.mu (single unlock below before store I/O).
		var projCopy *LeaderboardPayload
		s.mu.Lock()
		for i := range s.weights {
			if s.weights[i].PubkeyHex == pubHex {
				s.weights[i].OptOut = true
				s.weights[i].Excluded = true
				s.weights[i].Weight = 0
				s.weights[i].Reason = "opted_out"
			}
		}
		if s.cached != nil {
			filtered := make([]LeaderboardMiner, 0, len(s.cached.Miners))
			var removedRow *LeaderboardMiner
			for _, m := range s.cached.Miners {
				if _, mPub, err := decodeSS58Cached(m.SS58Address); err == nil && mPub == pubHex {
					mCopy := m
					removedRow = &mCopy
					continue
				}
				filtered = append(filtered, m)
			}
			if removedRow != nil {
				cp := *s.cached
				cp.Miners = filtered
				cp.Summary.OptedOutMiners++
				if cp.Summary.EligibleMiners > 0 {
					cp.Summary.EligibleMiners--
				}
				if removedRow.ActiveTier == ActiveTierNative {
					if cp.Summary.ActiveNativeMiners > 0 {
						cp.Summary.ActiveNativeMiners--
					}
				} else if removedRow.ActiveTier == ActiveTierBridge || removedRow.ActiveBridge {
					if cp.Summary.ActiveBridgeMiners > 0 {
						cp.Summary.ActiveBridgeMiners--
					}
				}
				cp.ActiveBridgeCount = cp.Summary.ActiveBridgeMiners
				s.cached = &cp
				projCopy = &cp
			}
		}
		s.mu.Unlock()
		if projCopy != nil {
			if err := s.resolveStore(ctx).UpdateLeaderboardProjection(ctx, projCopy, now); err != nil && s.cfg.OnWarning != nil {
				s.cfg.OnWarning("flop opt-out leaderboard projection update failed", err)
			}
		}
		return StatusOptedOut, nil
	}
	if err := s.store.ReenrollMiner(ctx, hashNonce(req.Nonce), pubHex, ss58Addr, strings.TrimSpace(req.Signature), now); err != nil {
		return "", err
	}
	return "reenrolled", nil
}

// UpdateProfile updates an actively claimed miner's opt-in display_handle and x_handle.
func (s *Service) UpdateProfile(ctx context.Context, req ProfileUpdateRequest, accountID string, ghID int64) (MinerClaimRecord, error) {
	if strings.TrimSpace(accountID) == "" || ghID <= 0 {
		return MinerClaimRecord{}, fmt.Errorf("%w: authenticated account and GitHub identity required", ErrForbidden)
	}
	ss58Addr := strings.TrimSpace(req.SS58Address)
	_, pub, err := ss58.DecodeSS58(ss58Addr)
	if err != nil {
		return MinerClaimRecord{}, fmt.Errorf("%w: invalid ss58_address: %v", ErrInvalidInput, err)
	}
	pubHex := ss58.CanonicalPubkeyHex(pub)
	displayHandle, err := ValidateDisplayHandle(req.DisplayHandle)
	if err != nil {
		return MinerClaimRecord{}, err
	}
	xHandle, err := ValidateXHandle(req.XHandle)
	if err != nil {
		return MinerClaimRecord{}, err
	}
	return s.store.UpdateProfile(ctx, pubHex, strings.TrimSpace(accountID), ghID, displayHandle, xHandle, s.now().UTC())
}

// DeleteAccountClaims removes the claims and handles of an account that is
// being closed (SPEC-005 §2.1i). The leaderboard drops them at its next refresh.
// It fails closed while a configured campaign database is unreachable (after
// attempting a reconnect) so closure never reports handles deleted against the
// empty in-memory fallback.
func (s *Service) DeleteAccountClaims(ctx context.Context, accountID string) error {
	store, err := s.currentStore(ctx, true)
	if err != nil {
		return err
	}
	return store.DeleteAccountClaims(ctx, strings.TrimSpace(accountID))
}

// MyMiners lists all active miner claims owned by the authenticated GitHub user.
func (s *Service) MyMiners(ctx context.Context, accountID string, ghID int64) (MyMinersResponse, error) {
	if strings.TrimSpace(accountID) == "" || ghID <= 0 {
		return MyMinersResponse{}, fmt.Errorf("%w: authenticated account and GitHub identity required", ErrForbidden)
	}
	miners, err := s.store.ListMyMiners(ctx, strings.TrimSpace(accountID), ghID)
	if err != nil {
		return MyMinersResponse{}, err
	}
	return MyMinersResponse{
		Miners:    miners,
		MaxClaims: MaxClaimsPerGitHubUser,
	}, nil
}
