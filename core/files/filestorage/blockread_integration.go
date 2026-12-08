//go:build integration

package filestorage

import "context"

var beforeBlockRead = func(context.Context) error { return nil }

// ObserveIntegrationBlockRead runs at the actual Heart BlockGet handler.
// Set the observer before starting the process's application.
func ObserveIntegrationBlockRead(fn func(context.Context) error) { beforeBlockRead = fn }
