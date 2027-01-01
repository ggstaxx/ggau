//go:build !darwin && !windows

package aac

import "github.com/ggstaxx/ggau"

func openPlatformEncoder(ggau.Format, int) (packetEncoder, error) {
	return nil, unsupported("AAC encoding is not supported on this platform")
}
