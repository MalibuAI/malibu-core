package storage

import "context"

type reservationOwnerKey struct{}

// WithReservationOwner makes the store stamp owner on the reservations that a
// call with this context admits, instead of the store's own instance: the call
// comes from another gateway, which still runs the answer.
func WithReservationOwner(ctx context.Context, owner string) context.Context {
	return context.WithValue(ctx, reservationOwnerKey{}, owner)
}

// ReservationOwner returns the owner to stamp: the context's, or own.
func ReservationOwner(ctx context.Context, own string) string {
	if v, ok := ctx.Value(reservationOwnerKey{}).(string); ok {
		return v
	}
	return own
}
