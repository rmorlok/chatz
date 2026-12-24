package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStorageConfiguration(t *testing.T) {
	for _, raw := range []string{
		"storage: {provider: s3, bucket: private, region: us-east-1}",
		"storage: {provider: s3, bucket: private, region: us-east-1, endpoint: https://example.test}",
		"localDevelopment: true\nstorage: {provider: s3, bucket: private, region: us-east-1, endpoint: http://seaweedfs:8333}",
	} {
		cfg, err := Decode(strings.NewReader(raw), All)
		require.NoError(t, err)
		require.Nil(t, cfg.Storage.Credentials)
	}
	for _, raw := range []string{
		"provider: unsupported",
		"provider: s3, endpoint: http://127.0.0.1:18333",
		"provider: s3, endpoint: https://user:secret@example.org",
		"provider: s3, credentials: {accessKey: secret}",
		"provider: s3, credentials: {accessKey: secret, secretKey: ''}",
	} {
		_, err := Decode(strings.NewReader("storage: {bucket: chatz, region: us-east-1, "+raw+"}"), Worker)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	}
}
