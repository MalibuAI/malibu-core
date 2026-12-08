//go:build !linux

package confinement

// Enforce returns ErrUnsupportedPlatform when policy.RequireOSConfinement is
// true on non-Linux hosts, and is a no-op otherwise.
func Enforce(policy Policy) error {
	if policy.RequireOSConfinement || policy.RequireLandlock {
		return ErrUnsupportedPlatform
	}
	return nil
}
