package backend

import "context"

// RecordReservation checks a set of immutable, scope-local records before
// commit. Sizes include the binary key and value. Replays report the original
// sizes so a caller can settle a previously interrupted reservation.
type RecordReservation func(ctx context.Context, records map[string]uint64) error
type recordReservationKey struct{}

func WithRecordReservation(ctx context.Context, reserve RecordReservation) context.Context {
	return context.WithValue(ctx, recordReservationKey{}, reserve)
}

func RecordReservationFrom(ctx context.Context) RecordReservation {
	reserve, _ := ctx.Value(recordReservationKey{}).(RecordReservation)
	return reserve
}
