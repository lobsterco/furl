// Command s3mkbucket creates a bucket on an S3-compatible endpoint. It exists
// so the local emulator script can prepare a bucket without a separate client,
// and doubles as a quick way to point furl at a fresh emulator by hand.
//
//	go run ./scripts/s3mkbucket -endpoint http://127.0.0.1:9000 -bucket furl
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

func main() {
	endpoint := flag.String("endpoint", "http://127.0.0.1:9000", "S3-compatible endpoint")
	bucket := flag.String("bucket", "furl", "bucket to create")
	region := flag.String("region", "us-east-1", "region")
	flag.Parse()

	if *bucket == "" {
		fail("bucket is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(*region))
	if err != nil {
		fail("load aws config: %v", err)
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(*endpoint)
		o.UsePathStyle = true
	})

	_, err = client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(*bucket)})
	if err == nil {
		fmt.Printf("created bucket %s at %s\n", *bucket, *endpoint)
		return
	}

	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "BucketAlreadyOwnedByYou", "BucketAlreadyExists":
			fmt.Printf("bucket %s already exists\n", *bucket)
			return
		}
	}
	if strings.Contains(err.Error(), "BucketAlreadyOwnedByYou") {
		fmt.Printf("bucket %s already exists\n", *bucket)
		return
	}
	fail("create bucket %s: %v", *bucket, err)
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "s3mkbucket: "+format+"\n", args...)
	os.Exit(1)
}
