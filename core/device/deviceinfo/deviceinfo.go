// Package deviceinfo finds out what the device heart runs on is: its model,
// chip, OS version and kind. Everything here is best effort. A field that
// cannot be found stays empty, nothing returns an error, and what the client
// passed in InitialSetParameters always wins over what was detected.
package deviceinfo

import (
	"context"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// detectTimeout bounds the whole detection: it may run a system tool.
const detectTimeout = 5 * time.Second

// Info is what is known about this device.
type Info struct {
	Model     string
	Chip      string
	OSVersion string
	Hostname  string
	Kind      model.DeviceStatusKind
}

// Detect reads what the OS tells about the device and applies the client's
// values over it. On a mobile build nothing is read from the OS.
func Detect(ctx context.Context, clientModel string, clientKind model.DeviceStatusKind) Info {
	ctx, cancel := context.WithTimeout(ctx, detectTimeout)
	defer cancel()
	info := detect(ctx)
	if hostname, err := os.Hostname(); err == nil {
		info.Hostname = cleanHostname(hostname)
	}
	return merge(info, clientModel, clientKind, defaultKind, modelKind)
}

// merge applies the client's values over the detected ones, and fallback
// where neither gave a kind. A client that names the model and no kind has
// the kind taken from its model where the model tells (kindOf): the kind
// detected belongs to the model detected, which the client's replaced.
func merge(detected Info, clientModel string, clientKind, fallback model.DeviceStatusKind, kindOf func(modelName string) model.DeviceStatusKind) Info {
	if m := strings.TrimSpace(clientModel); m != "" {
		detected.Model = m
		if kind := kindOf(m); kind != model.DeviceStatus_Unknown {
			detected.Kind = kind
		}
	}
	if clientKind != model.DeviceStatus_Unknown {
		detected.Kind = clientKind
	}
	if detected.Kind == model.DeviceStatus_Unknown {
		detected.Kind = fallback
	}
	return detected
}

// cleanHostname drops the hostnames that name no device: phones report
// "localhost".
func cleanHostname(hostname string) string {
	hostname = strings.TrimSpace(hostname)
	if hostname == "localhost" {
		return ""
	}
	return hostname
}

// placeholders are what firmware reports when the vendor filled nothing in.
var placeholders = []string{
	"to be filled by o.e.m.",
	"system product name",
	"default string",
	"not specified",
	"none",
	"unknown",
	"o.e.m.",
}

// cleanProductName returns a firmware product name, or "" for a placeholder.
func cleanProductName(name string) string {
	name = strings.TrimSpace(strings.Trim(name, "\x00"))
	if slices.Contains(placeholders, strings.ToLower(name)) {
		return ""
	}
	return name
}

// isServerFamily recognizes the platform families gopsutil reports for a
// server OS: "Server" and "Server (Domain Controller)".
func isServerFamily(family string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(family)), "server")
}

// desktopKind is the kind of a desktop OS install.
func desktopKind(server, battery bool) model.DeviceStatusKind {
	switch {
	case server:
		return model.DeviceStatus_Server
	case battery:
		return model.DeviceStatus_Laptop
	}
	return model.DeviceStatus_Desktop
}
