//go:build integration

package secrets

import (
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/stretchr/testify/require"

	localcloud "github.com/arngrimur/bilcool_monolith/testing/aws"
)

func TestAWSProviderAgainstLocalStack(t *testing.T) {
	cloud := localcloud.SetupLocalCloud(t, "secretsmanager")
	defer cloud.TearDown(t)
	client := secretsmanager.NewFromConfig(cloud.CreateConfig(t))

	name := "bilcool-bookings-database-url"
	value := "postgres://bookings:pw@db:5432/bilcool?sslmode=require"
	_, err := client.CreateSecret(t.Context(), &secretsmanager.CreateSecretInput{Name: &name, SecretString: &value})
	require.NoError(t, err)

	p := NewAWSProvider(client)
	got, err := p.Get(t.Context(), Key{Service: "bookings", Name: "database-url"})
	require.NoError(t, err)
	require.Equal(t, value, got)

	_, err = p.Get(t.Context(), Key{Service: "bookings", Name: "mapbox-access-token"})
	require.True(t, errors.Is(err, ErrNotFound), "a missing secret in LocalStack maps to ErrNotFound, got %v", err)
}

func TestNewSelectsAWSProvider(t *testing.T) {
	t.Setenv(EnvVar, AWS)
	t.Setenv("AWS_REGION", "eu-north-1")
	p, err := New(t.Context())
	require.NoError(t, err)
	require.IsType(t, &AWSProvider{}, p)
}
