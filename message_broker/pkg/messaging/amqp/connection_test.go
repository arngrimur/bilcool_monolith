package amqp

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewConnectionRejectsBadURLsWithoutLeakingThem(t *testing.T) {
	for _, url := range []string{
		"http://user:s3cret@host/",       // wrong scheme
		"amqp://user:s3cr%et@host/",      // invalid percent-encoding: url.Parse quotes the whole URL
		"amqp://user:s3cret@host /vhost", // whitespace
	} {
		_, err := newConnection(url)
		require.Error(t, err, url)
		require.NotContains(t, err.Error(), "s3cr", "the password must never appear in an error")
	}
	_, err := newConnection("")
	require.ErrorContains(t, err, "empty")
	_, err = newConnection("amqps://user:s3cret@broker.example:5671/%2f")
	require.NoError(t, err, "a valid URL is accepted without dialling")
}
