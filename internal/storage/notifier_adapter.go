package storage

import "context"

// NotifierWatermarkStore binds the watermark methods to one notifier name.
type NotifierWatermarkStore struct {
	P    *Postgres
	Name string
}

func (s NotifierWatermarkStore) Watermark(ctx context.Context) (int64, error) {
	return s.P.NotifierWatermark(ctx, s.Name)
}

func (s NotifierWatermarkStore) SetWatermark(ctx context.Context, id int64) error {
	return s.P.SetNotifierWatermark(ctx, s.Name, id)
}
