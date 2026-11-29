package secrets

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
)

// SecretsManagerAPI is the part of the AWS Secrets Manager client the AWS provider uses.
type SecretsManagerAPI interface {
	GetSecretValue(ctx context.Context, params *secretsmanager.GetSecretValueInput, optFns ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error)
}

// AWSProvider reads secrets from AWS Secrets Manager. The secret ID is Key.String(), e.g.
// "bilcool-bookings-database-url", and the value is the secret's string value.
type AWSProvider struct {
	client SecretsManagerAPI
}

// NewAWSProvider returns a provider that reads through client.
func NewAWSProvider(client SecretsManagerAPI) *AWSProvider {
	return &AWSProvider{client: client}
}

// Get returns the secret's current string value. A secret that does not exist wraps ErrNotFound; a secret that
// holds only a binary value is an error. Errors never contain the value.
func (p *AWSProvider) Get(ctx context.Context, key Key) (string, error) {
	out, err := p.client.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: aws.String(key.String())})
	var notFound *types.ResourceNotFoundException
	if errors.As(err, &notFound) {
		return "", fmt.Errorf("%s (AWS Secrets Manager): %w", key, ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("reading %s from AWS Secrets Manager: %w", key, err)
	}
	if out.SecretString == nil {
		return "", fmt.Errorf("%s in AWS Secrets Manager has no string value", key)
	}
	return *out.SecretString, nil
}
