package storage

import (
	"context"
	"errors"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// Statements is what the controller needs. There is deliberately no Delete.
type Statements interface {
	Ensure(ctx context.Context, name string, tags map[string]string) error
	Tag(ctx context.Context, name string, tags map[string]string) error
}

type S3Statements struct {
	c      *s3.Client
	region string
}

func NewS3(ctx context.Context) (*S3Statements, error) {
	cfg, err := config.LoadDefaultConfig(ctx) // env vars, ~/.aws profiles, SSO
	if err != nil {
		return nil, err
	}
	c := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if ep := os.Getenv("S3_ENDPOINT"); ep != "" { // set for LocalStack only
			o.BaseEndpoint = aws.String(ep)
			o.UsePathStyle = true
		}
	})
	return &S3Statements{c: c, region: cfg.Region}, nil
}

func (s *S3Statements) Ensure(ctx context.Context, name string, tags map[string]string) error {
	_, err := s.c.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(name)})
	var nf *types.NotFound
	switch {
	case err == nil:
		// exists: go on to the settings
	case errors.As(err, &nf):
		in := &s3.CreateBucketInput{Bucket: aws.String(name)}
		if s.region != "us-east-1" {
			in.CreateBucketConfiguration = &types.CreateBucketConfiguration{
				LocationConstraint: types.BucketLocationConstraint(s.region),
			}
		}
		var owned *types.BucketAlreadyOwnedByYou
		if _, err := s.c.CreateBucket(ctx, in); err != nil && !errors.As(err, &owned) {
			return err
		}
	default:
		return err // e.g. 403: someone else owns this name
	}

	if _, err := s.c.PutPublicAccessBlock(ctx, &s3.PutPublicAccessBlockInput{
		Bucket: aws.String(name),
		PublicAccessBlockConfiguration: &types.PublicAccessBlockConfiguration{
			BlockPublicAcls: aws.Bool(true), IgnorePublicAcls: aws.Bool(true),
			BlockPublicPolicy: aws.Bool(true), RestrictPublicBuckets: aws.Bool(true),
		},
	}); err != nil {
		return err
	}
	if _, err := s.c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
		Bucket:                  aws.String(name),
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
	}); err != nil {
		return err
	}
	return s.Tag(ctx, name, tags)
}

func (s *S3Statements) Tag(ctx context.Context, name string, tags map[string]string) error {
	set := make([]types.Tag, 0, len(tags))
	for k, v := range tags {
		set = append(set, types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	_, err := s.c.PutBucketTagging(ctx, &s3.PutBucketTaggingInput{
		Bucket: aws.String(name), Tagging: &types.Tagging{TagSet: set}, // replaces the whole tag set
	})
	return err
}
