//go:build darwin && !ios && !gomobile

package deviceinfo

import (
	"context"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

const defaultKind = model.DeviceStatus_Desktop

// ioregTimeout bounds the one system tool that is run.
const ioregTimeout = 2 * time.Second

func detect(ctx context.Context) Info {
	info := Info{Chip: chip(ctx)}
	family, version := platform(ctx)
	info.OSVersion = version
	info.Model = macModel(ctx)
	if info.Model != "" {
		// without a model nothing tells a laptop from a desktop
		info.Kind = desktopKind(isServerFamily(family), isMacBook(info.Model))
	}
	return info
}

// macModel is the marketing name from the IORegistry ("MacBook Air (M2,
// 2022)"), which Apple silicon Macs have, or the model identifier
// ("Mac14,2").
func macModel(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, ioregTimeout)
	defer cancel()
	out, err := readIoreg(ctx)
	if err == nil {
		if name := cleanProductName(parseIoregProductName(out)); name != "" {
			return name
		}
	}
	identifier, err := readHwModel()
	if err != nil {
		return ""
	}
	return identifier
}

// The two probes, replaced in tests.
var (
	readIoreg = func(ctx context.Context) ([]byte, error) {
		return exec.CommandContext(ctx, "/usr/sbin/ioreg", "-r", "-d", "1", "-n", "product").Output()
	}
	readHwModel = func() (string, error) {
		return unix.Sysctl("hw.model")
	}
)

// modelKind is the kind a model name tells by itself: a MacBook is a laptop.
// Any other name says nothing.
func modelKind(modelName string) model.DeviceStatusKind {
	if isMacBook(modelName) {
		return model.DeviceStatus_Laptop
	}
	return model.DeviceStatus_Unknown
}

var ioregProductName = regexp.MustCompile(`"product-name"\s*=\s*<"([^"]*)">`)

// parseIoregProductName reads the product name from the output of
// `ioreg -r -d 1 -n product`: a line like
//
//	"product-name" = <"MacBook Air (M2, 2022)">
func parseIoregProductName(out []byte) string {
	m := ioregProductName.FindSubmatch(out)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(string(m[1]))
}

// isMacBook tells a laptop from a desktop by the Mac's model name
// ("MacBook Air (M2, 2022)") or identifier ("MacBookPro18,3").
func isMacBook(modelName string) bool {
	return strings.Contains(strings.ToLower(modelName), "macbook")
}
