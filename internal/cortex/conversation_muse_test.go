package cortex

import "testing"

func TestValidConvProvider_Muse(t *testing.T) {
	if !validConvProvider("muse") {
		t.Error("muse has a headless worker path, so it must be a valid cloud-agent override")
	}
}
