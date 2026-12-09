package metrics

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestService_IsEnabled(t *testing.T) {
	// given
	s := NewService()
	want := []bool{false, true, false}

	// when
	got := []bool{s.IsEnabled()}
	s.SetEnabled(true)
	got = append(got, s.IsEnabled())
	s.SetEnabled(false)
	got = append(got, s.IsEnabled())

	// then
	assert.Equal(t, want, got)
}
