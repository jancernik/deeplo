package ssh

import "time"

func SetHandshakeTimeout(timeout time.Duration) (restore func()) {
	original := handshakeTimeout
	handshakeTimeout = timeout
	return func() { handshakeTimeout = original }
}
