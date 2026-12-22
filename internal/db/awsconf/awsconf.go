// Package awsconf is the AWS login and region handling the DynamoDB and Athena drivers share.
package awsconf

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/smithy-go/logging"

	"manydb/internal/config"
)

var RegionRe = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-\d+$`)

// Regions is a static list: listing them needs ec2:DescribeRegions, which a DynamoDB-only login lacks.
var Regions = strings.Fields(`af-south-1 ap-east-1 ap-northeast-1 ap-northeast-2 ap-northeast-3 ap-south-1 ap-south-2
	ap-southeast-1 ap-southeast-2 ap-southeast-3 ap-southeast-4 ca-central-1 eu-central-1 eu-central-2 eu-north-1 eu-south-1
	eu-south-2 eu-west-1 eu-west-2 eu-west-3 il-central-1 me-central-1 me-south-1 sa-east-1 us-east-1 us-east-2 us-west-1 us-west-2`)

// Load reads the AWS configuration of a connection: its access key (user / secret, with an optional session token) or
// the default chain (environment, shared config, SSO, instance role), and Options profile.
func Load(ctx context.Context, c config.Connection, hc aws.HTTPClient, region, secret, token string) (aws.Config, error) {
	if region != "" && !RegionRe.MatchString(region) {
		return aws.Config{}, fmt.Errorf("region %q is not an AWS region name (like us-east-1)", region)
	}
	if (c.User == "") != (secret == "") {
		return aws.Config{}, errors.New("give both the access key id (user) and the secret access key (password), or neither to use the default AWS credential chain")
	}
	// throttling (ProvisionedThroughputExceeded and friends) is retried with exponential backoff, at most 5s apart;
	// the SDK logger would write over the terminal UI, so it is silenced
	retryer := func() aws.Retryer {
		return retry.AddWithMaxBackoffDelay(retry.NewStandard(func(o *retry.StandardOptions) { o.MaxAttempts = 8 }), 5*time.Second)
	}
	opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithHTTPClient(hc), awsconfig.WithRetryer(retryer), awsconfig.WithAppID("manydb"), awsconfig.WithLogger(logging.Nop{})}
	if region != "" {
		opts = append(opts, awsconfig.WithRegion(region))
	}
	if p := c.Options["profile"]; p != "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(p))
	}
	if c.User != "" {
		opts = append(opts, awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(c.User, secret, token)))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return cfg, fmt.Errorf("aws config: %w", err)
	}
	return cfg, nil
}
