//go:build !darwin && !windows

package native

import "io"

func openPlatformFile(string, options) (decoderBackend, error) {
	return nil, unsupported("native audio decoding is not supported on this platform")
}

func openPlatformReader(io.Reader, options) (decoderBackend, error) {
	return nil, unsupported("native audio decoding is not supported on this platform")
}
