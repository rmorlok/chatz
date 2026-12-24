// Package storage addresses private objects within a conversation. Callers
// must authorize the conversation and resolve object references in Postgres.
package storage

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"regexp"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/logging"

	"github.com/rmorlok/chatz/internal/config"
)

type Store struct {
	client    *s3.Client
	bucket    string
	transport *http.Transport
}

// New configures the SDK without touching the bucket. Text conversations
// don't need storage to be reachable. Credentials default to the AWS chain.
func New(ctx context.Context, cfg config.Storage) (*Store, error) {
	transport := awshttp.NewBuildableClient().GetTransport()
	options := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(string(cfg.Region)),
		awsconfig.WithLogger(logging.Nop{}),
		awsconfig.WithHTTPClient(&http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}),
	}
	if keys := cfg.Credentials; keys != nil {
		options = append(options, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(string(keys.AccessKey), string(keys.SecretKey), "")))
	}
	settings, err := awsconfig.LoadDefaultConfig(ctx, options...)
	if err != nil {
		transport.CloseIdleConnections()
		return nil, errors.New("cannot configure object storage")
	}
	client := s3.NewFromConfig(settings, func(options *s3.Options) {
		options.UsePathStyle = cfg.PathStyle
		if cfg.Endpoint != "" {
			options.BaseEndpoint = aws.String(string(cfg.Endpoint))
		}
	})
	return &Store{client: client, bucket: string(cfg.Bucket), transport: transport}, nil
}

func (s *Store) Close() { s.transport.CloseIdleConnections() }

var (
	conversationID = regexp.MustCompile(`^cnv_[A-Za-z0-9]{16}$`)
	// rand.Text returns at least 128 random bits using unpadded base32.
	objectToken = regexp.MustCompile(`^[A-Z2-7]{26,}$`)
	ErrNotFound = errors.New("object not found")
)

func key(conversation, token string) (*string, error) {
	if !conversationID.MatchString(conversation) || !objectToken.MatchString(token) {
		return nil, errors.New("invalid object reference")
	}
	return aws.String("chatz/" + conversation + "/" + token), nil
}

// Put returns the opaque storage token, independent of any public resource ID.
func (s *Store) Put(ctx context.Context, conversation string, body io.ReadSeeker) (string, error) {
	token := rand.Text()
	name, err := key(conversation, token)
	if err != nil {
		return "", err
	}
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{Bucket: &s.bucket, Key: name, Body: body})
	if err != nil {
		return "", errors.New("cannot write object")
	}
	return token, nil
}

// Open returns a stream. The caller owns closing it.
func (s *Store) Open(ctx context.Context, conversation, token string) (io.ReadCloser, error) {
	name, err := key(conversation, token)
	if err != nil {
		return nil, err
	}
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: name})
	if err != nil {
		var missing *types.NoSuchKey
		if errors.As(err, &missing) {
			return nil, ErrNotFound
		}
		return nil, errors.New("cannot read object")
	}
	return out.Body, nil
}

func (s *Store) Delete(ctx context.Context, conversation, token string) error {
	name, err := key(conversation, token)
	if err != nil {
		return err
	}
	_, err = s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: name})
	if err != nil {
		return errors.New("cannot delete object")
	}
	return nil
}
