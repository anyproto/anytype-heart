//go:build !integration

package filestorage

import "context"

func beforeBlockRead(context.Context) error { return nil }
