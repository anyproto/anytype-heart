package deviceinfo

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

func TestCleanProductName(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{name: "real name with a newline", in: "ThinkPad X1 Carbon Gen 11\n", want: "ThinkPad X1 Carbon Gen 11"},
		{name: "placeholder", in: "To Be Filled By O.E.M.", want: ""},
		{name: "another placeholder", in: "System Product Name\n", want: ""},
		{name: "default string", in: "Default string", want: ""},
		{name: "empty", in: "", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, cleanProductName(tc.in))
		})
	}
}

func TestIsServerFamily(t *testing.T) {
	for _, tc := range []struct {
		family string
		want   bool
	}{
		{family: "Server", want: true},
		{family: "Server (Domain Controller)", want: true},
		{family: "Standalone Workstation", want: false},
		{family: "debian", want: false},
		{family: "", want: false},
	} {
		t.Run(tc.family, func(t *testing.T) {
			assert.Equal(t, tc.want, isServerFamily(tc.family))
		})
	}
}

func TestDesktopKind(t *testing.T) {
	assert.Equal(t, model.DeviceStatus_Server, desktopKind(true, true))
	assert.Equal(t, model.DeviceStatus_Laptop, desktopKind(false, true))
	assert.Equal(t, model.DeviceStatus_Desktop, desktopKind(false, false))
}

func TestMerge(t *testing.T) {
	detected := Info{Model: "MacBook Air (M2, 2022)", Chip: "Apple M2", Kind: model.DeviceStatus_Laptop}
	noKind := func(string) model.DeviceStatusKind { return model.DeviceStatus_Unknown }
	macBookIsLaptop := func(name string) model.DeviceStatusKind {
		if name == "MacBook Air" {
			return model.DeviceStatus_Laptop
		}
		return model.DeviceStatus_Unknown
	}
	for _, tc := range []struct {
		name        string
		detected    Info
		clientModel string
		clientKind  model.DeviceStatusKind
		fallback    model.DeviceStatusKind
		kindOf      func(string) model.DeviceStatusKind
		want        Info
	}{
		{
			name:     "client sent nothing, detection is kept",
			detected: detected,
			fallback: model.DeviceStatus_Desktop,
			kindOf:   noKind,
			want:     detected,
		},
		{
			name:        "client values win",
			detected:    detected,
			clientModel: " Build server ",
			clientKind:  model.DeviceStatus_Server,
			fallback:    model.DeviceStatus_Desktop,
			kindOf:      noKind,
			want:        Info{Model: "Build server", Chip: "Apple M2", Kind: model.DeviceStatus_Server},
		},
		{
			name:     "nothing detected on mobile and nothing sent, phone",
			detected: Info{},
			fallback: model.DeviceStatus_Phone,
			kindOf:   noKind,
			want:     Info{Kind: model.DeviceStatus_Phone},
		},
		{
			name:        "mobile client names a tablet",
			detected:    Info{},
			clientModel: "iPad Pro",
			clientKind:  model.DeviceStatus_Tablet,
			fallback:    model.DeviceStatus_Phone,
			kindOf:      noKind,
			want:        Info{Model: "iPad Pro", Kind: model.DeviceStatus_Tablet},
		},
		{
			name:        "client names the model and no kind: the kind follows its model, not the detected one",
			detected:    Info{Model: "Mac14,2", Kind: model.DeviceStatus_Desktop},
			clientModel: "MacBook Air",
			fallback:    model.DeviceStatus_Desktop,
			kindOf:      macBookIsLaptop,
			want:        Info{Model: "MacBook Air", Kind: model.DeviceStatus_Laptop},
		},
		{
			name:        "client names a model that tells no kind: the detected kind stays",
			detected:    Info{Model: "Mac14,2", Kind: model.DeviceStatus_Desktop},
			clientModel: "Studio machine",
			fallback:    model.DeviceStatus_Desktop,
			kindOf:      macBookIsLaptop,
			want:        Info{Model: "Studio machine", Kind: model.DeviceStatus_Desktop},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := merge(tc.detected, tc.clientModel, tc.clientKind, tc.fallback, tc.kindOf)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCleanHostname(t *testing.T) {
	assert.Equal(t, "", cleanHostname("localhost"))
	assert.Equal(t, "my-laptop.local", cleanHostname("my-laptop.local\n"))
}
