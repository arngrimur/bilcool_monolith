package secrets

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
	"github.com/stretchr/testify/require"
)

type fakeSecretsManager struct {
	values  map[string]*secretsmanager.GetSecretValueOutput
	err     error
	lastIds []string
}

func (f *fakeSecretsManager) GetSecretValue(_ context.Context, in *secretsmanager.GetSecretValueInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	f.lastIds = append(f.lastIds, *in.SecretId)
	if f.err != nil {
		return nil, f.err
	}
	if out, ok := f.values[*in.SecretId]; ok {
		return out, nil
	}
	return nil, &types.ResourceNotFoundException{}
}

func TestAWSProviderGet(t *testing.T) {
	value := "postgres://example"
	fake := &fakeSecretsManager{values: map[string]*secretsmanager.GetSecretValueOutput{
		"bilcool-event-ledger-database-url": {SecretString: &value},
		"bilcool-bookings-binary":           {SecretBinary: []byte{1, 2}},
	}}
	p := NewAWSProvider(fake)

	got, err := p.Get(t.Context(), Key{Service: "event_ledger", Name: "database-url"})
	require.NoError(t, err)
	require.Equal(t, value, got)
	require.Equal(t, []string{"bilcool-event-ledger-database-url"}, fake.lastIds, "the secret ID is Key.String()")

	_, err = p.Get(t.Context(), Key{Service: "bookings", Name: "missing"})
	require.True(t, errors.Is(err, ErrNotFound))
	require.ErrorContains(t, err, "bilcool-bookings-missing")

	_, err = p.Get(t.Context(), Key{Service: "bookings", Name: "binary"})
	require.ErrorContains(t, err, "no string value")
	require.False(t, errors.Is(err, ErrNotFound))
}

func TestAWSProviderOtherErrorsAreNotNotFound(t *testing.T) {
	p := NewAWSProvider(&fakeSecretsManager{err: errors.New("access denied")})
	_, err := p.Get(t.Context(), Key{Service: "bookings", Name: "database-url"})
	require.ErrorContains(t, err, "access denied")
	require.False(t, errors.Is(err, ErrNotFound), "an access error must not be mistaken for an optional secret that is absent")
}
