//go:build darwin && !ios && !gomobile

package deviceinfo

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// Detection is best effort, so the test asserts only what every Mac can
// answer: the hw.model fallback always yields a model, and a model yields a
// kind.
func TestDetect_Darwin(t *testing.T) {
	got := Detect(context.Background(), "", model.DeviceStatus_Unknown)

	assert.NotEmpty(t, got.Model)
	assert.NotEqual(t, model.DeviceStatus_Unknown, got.Kind)
	t.Logf("detected: %+v", got)
}

func TestParseIoregProductName(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  string
		want string
	}{
		{
			name: "apple silicon product node",
			out: `+-o product  <class IOPlatformDevice, id 0x100000117, registered, matched, active, busy 0 (0 ms), retain 8>
    {
      "product-id" = <0a000000>
      "product-name" = <"MacBook Air (M2, 2022)">
      "product-description" = <"MacBook Air (M2, 2022)">
    }`,
			want: "MacBook Air (M2, 2022)",
		},
		{name: "no product node", out: "", want: ""},
		{name: "node without the property", out: `"product-id" = <0a000000>`, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, parseIoregProductName([]byte(tc.out)))
		})
	}
}

func TestIsMacBook(t *testing.T) {
	for _, tc := range []struct {
		name  string
		model string
		want  bool
	}{
		{name: "marketing name of a laptop", model: "MacBook Air (M2, 2022)", want: true},
		{name: "model identifier of a laptop", model: "MacBookPro18,3", want: true},
		{name: "desktop", model: "Mac mini (2023)", want: false},
		{name: "new style identifier says nothing, desktop assumed", model: "Mac14,2", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isMacBook(tc.model))
		})
	}
}

func TestDetect_DarwinWithFailedProbes(t *testing.T) {
	// failProbes makes the IORegistry read fail and the sysctl return what
	// hwModel says.
	failProbes := func(t *testing.T, hwModel string, hwErr error) {
		ioreg, hw := readIoreg, readHwModel
		t.Cleanup(func() { readIoreg, readHwModel = ioreg, hw })
		readIoreg = func(context.Context) ([]byte, error) { return nil, errors.New("ioreg failed") }
		readHwModel = func() (string, error) { return hwModel, hwErr }
	}
	t.Run("the identifier is the model, and says desktop", func(t *testing.T) {
		// given
		failProbes(t, "Mac14,2", nil)

		// when
		got := Detect(context.Background(), "", model.DeviceStatus_Unknown)

		// then
		assert.Equal(t, "Mac14,2", got.Model)
		assert.Equal(t, model.DeviceStatus_Desktop, got.Kind)
	})
	t.Run("a MacBook named by the client is a laptop, whatever the identifier said", func(t *testing.T) {
		// given
		failProbes(t, "Mac14,2", nil)

		// when
		got := Detect(context.Background(), "MacBook Air", model.DeviceStatus_Unknown)

		// then
		assert.Equal(t, "MacBook Air", got.Model)
		assert.Equal(t, model.DeviceStatus_Laptop, got.Kind)
	})
	t.Run("both probes fail: no model, and the default kind", func(t *testing.T) {
		// given
		failProbes(t, "", errors.New("sysctl failed"))

		// when
		got := Detect(context.Background(), "", model.DeviceStatus_Unknown)

		// then
		assert.Empty(t, got.Model)
		assert.Equal(t, model.DeviceStatus_Desktop, got.Kind)
	})
}
