package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"sort"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
)

type dynamoConfig struct {
	Table       string
	Region      string
	Endpoint    string // set for DynamoDB Local
	CreateTable bool   // local dev only; on AWS Terraform owns the table
	TTLDays     int
}

func dynamoConfigFromEnv() dynamoConfig {
	return dynamoConfig{
		Table:       getenv("DDB_TABLE", "shopping-carts"),
		Region:      getenv("AWS_REGION", "us-east-1"),
		Endpoint:    getenv("DDB_ENDPOINT", ""),
		CreateTable: getenv("DDB_CREATE_TABLE", "false") == "true",
		TTLDays:     envInt("CART_TTL_DAYS", 30),
	}
}

// DynamoStore keeps one item per cart:
//
//	shopping_cart_id (N, partition key)
//	customer_id      (N)
//	items            (M)  product_id (as string) -> quantity (N)
//	created_at, updated_at (S, RFC3339Nano)
//	expires_at       (N)  epoch seconds, DynamoDB TTL attribute
//
// Every endpoint is a single-item operation on the partition key:
// create = PutItem, get = GetItem, add item = UpdateItem.
type DynamoStore struct {
	client *dynamodb.Client
	table  string
	ttl    time.Duration
}

func NewDynamoStore(ctx context.Context, cfg dynamoConfig) (*DynamoStore, error) {
	opts := []func(*config.LoadOptions) error{
		config.WithRegion(cfg.Region),
		// Throttling and 5xx are retried by the SDK with exponential
		// backoff + jitter. 5 attempts, backoff capped at 1s, keeps the
		// worst case inside our 3s request deadline.
		config.WithRetryer(func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.MaxAttempts = 5
				o.MaxBackoff = time.Second
			})
		}),
	}
	if cfg.Endpoint != "" {
		// DynamoDB Local accepts any credentials.
		opts = append(opts, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("local", "local", "")))
	}
	awsCfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, err
	}
	client := dynamodb.NewFromConfig(awsCfg, func(o *dynamodb.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
	})
	s := &DynamoStore{client: client, table: cfg.Table, ttl: time.Duration(cfg.TTLDays) * 24 * time.Hour}
	if cfg.CreateTable {
		// DynamoDB Local can take a few seconds to start, so keep trying
		// for up to a minute instead of crashing the container.
		deadline := time.Now().Add(time.Minute)
		for {
			err := s.ensureTable(ctx)
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				return nil, err
			}
			log.Printf("dynamodb: table setup failed, retrying: %v", err)
			time.Sleep(2 * time.Second)
		}
	}
	return s, nil
}

func (s *DynamoStore) ensureTable(ctx context.Context) error {
	_, err := s.client.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName:            aws.String(s.table),
		BillingMode:          types.BillingModePayPerRequest,
		AttributeDefinitions: []types.AttributeDefinition{{AttributeName: aws.String("shopping_cart_id"), AttributeType: types.ScalarAttributeTypeN}},
		KeySchema:            []types.KeySchemaElement{{AttributeName: aws.String("shopping_cart_id"), KeyType: types.KeyTypeHash}},
	})
	var inUse *types.ResourceInUseException
	if err != nil && !errors.As(err, &inUse) {
		return fmt.Errorf("create table: %w", err)
	}
	log.Printf("dynamodb: table %s ready", s.table)
	return nil
}

func (s *DynamoStore) Name() string { return "dynamodb" }
func (s *DynamoStore) Close() error { return nil }

func (s *DynamoStore) Ping(ctx context.Context) error {
	_, err := s.client.DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: aws.String(s.table)})
	return classifyDynamo(err)
}

func idAttr(id int32) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(int64(id), 10)}
}

// CreateCart picks a random positive int32 id and writes it with
// attribute_not_exists, so a collision is detected instead of silently
// overwriting someone's cart. With a few million carts out of 2^31 ids a
// retry is rare, and random ids avoid a shared counter item (a hot key).
func (s *DynamoStore) CreateCart(ctx context.Context, customerID int32) (Cart, error) {
	now := time.Now().UTC()
	ts := now.Format(time.RFC3339Nano)
	for attempt := 0; attempt < 5; attempt++ {
		id := rand.Int32N(1<<31-1) + 1
		_, err := s.client.PutItem(ctx, &dynamodb.PutItemInput{
			TableName: aws.String(s.table),
			Item: map[string]types.AttributeValue{
				"shopping_cart_id": idAttr(id),
				"customer_id":      &types.AttributeValueMemberN{Value: strconv.FormatInt(int64(customerID), 10)},
				"items":            &types.AttributeValueMemberM{Value: map[string]types.AttributeValue{}},
				"created_at":       &types.AttributeValueMemberS{Value: ts},
				"updated_at":       &types.AttributeValueMemberS{Value: ts},
				"expires_at":       &types.AttributeValueMemberN{Value: strconv.FormatInt(now.Add(s.ttl).Unix(), 10)},
			},
			ConditionExpression: aws.String("attribute_not_exists(shopping_cart_id)"),
		})
		var ccf *types.ConditionalCheckFailedException
		if errors.As(err, &ccf) {
			log.Printf("dynamodb: cart id collision on %d, retrying", id)
			continue
		}
		if err != nil {
			return Cart{}, classifyDynamo(err)
		}
		return Cart{ShoppingCartID: id, CustomerID: customerID, Items: []Item{}, CreatedAt: now, UpdatedAt: now}, nil
	}
	return Cart{}, errors.New("could not allocate a unique cart id after 5 attempts")
}

func (s *DynamoStore) GetCart(ctx context.Context, id int32, opts ReadOptions) (Cart, error) {
	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(s.table),
		Key:            map[string]types.AttributeValue{"shopping_cart_id": idAttr(id)},
		ConsistentRead: aws.Bool(opts.Consistent),
	})
	if err != nil {
		return Cart{}, classifyDynamo(err)
	}
	if out.Item == nil {
		return Cart{}, ErrNotFound
	}
	return decodeCart(out.Item)
}

// AddItem is one UpdateItem:
//
//	SET items.#pid = if_not_exists(items.#pid, 0) + :q
//
// DynamoDB applies it atomically on the server, so two clients adding to
// the same cart can't lose each other's updates. The condition turns a
// missing cart into ConditionalCheckFailed -> 404 instead of creating a
// half-empty cart.
func (s *DynamoStore) AddItem(ctx context.Context, id, productID, qty int32) error {
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           aws.String(s.table),
		Key:                 map[string]types.AttributeValue{"shopping_cart_id": idAttr(id)},
		UpdateExpression:    aws.String("SET #items.#pid = if_not_exists(#items.#pid, :zero) + :q, updated_at = :now"),
		ConditionExpression: aws.String("attribute_exists(shopping_cart_id)"),
		ExpressionAttributeNames: map[string]string{
			"#items": "items", // "items" isn't reserved, but aliasing every name is a safe habit
			"#pid":   strconv.FormatInt(int64(productID), 10),
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":zero": &types.AttributeValueMemberN{Value: "0"},
			":q":    &types.AttributeValueMemberN{Value: strconv.FormatInt(int64(qty), 10)},
			":now":  &types.AttributeValueMemberS{Value: time.Now().UTC().Format(time.RFC3339Nano)},
		},
	})
	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		return ErrNotFound
	}
	return classifyDynamo(err)
}

// decodeCart converts the attribute-value map back to our Go struct.
// Numbers come back as strings (AttributeValueMemberN), so we parse them.
func decodeCart(item map[string]types.AttributeValue) (Cart, error) {
	var c Cart
	num := func(name string) (int64, error) {
		v, ok := item[name].(*types.AttributeValueMemberN)
		if !ok {
			return 0, fmt.Errorf("attribute %s missing or not a number", name)
		}
		return strconv.ParseInt(v.Value, 10, 32)
	}
	str := func(name string) time.Time {
		if v, ok := item[name].(*types.AttributeValueMemberS); ok {
			t, _ := time.Parse(time.RFC3339Nano, v.Value)
			return t
		}
		return time.Time{}
	}
	id, err := num("shopping_cart_id")
	if err != nil {
		return c, err
	}
	cust, err := num("customer_id")
	if err != nil {
		return c, err
	}
	c.ShoppingCartID, c.CustomerID = int32(id), int32(cust)
	c.CreatedAt, c.UpdatedAt = str("created_at"), str("updated_at")
	if m, ok := item["items"].(*types.AttributeValueMemberM); ok {
		for k, v := range m.Value {
			pid, err1 := strconv.ParseInt(k, 10, 32)
			n, ok := v.(*types.AttributeValueMemberN)
			if err1 != nil || !ok {
				return c, fmt.Errorf("bad item entry %q", k)
			}
			q, err2 := strconv.ParseInt(n.Value, 10, 32)
			if err2 != nil {
				return c, err2
			}
			c.Items = append(c.Items, Item{ProductID: int32(pid), Quantity: int32(q)})
		}
	}
	// Maps have no order; sort so the response matches MySQL's ORDER BY.
	sort.Slice(c.Items, func(i, j int) bool { return c.Items[i].ProductID < c.Items[j].ProductID })
	return c, nil
}

// classifyDynamo maps SDK errors to our sentinel errors. By the time we see
// a throttling error the SDK has already retried with backoff.
func classifyDynamo(err error) error {
	if err == nil {
		return nil
	}
	var (
		rnf      *types.ResourceNotFoundException
		pte      *types.ProvisionedThroughputExceededException
		rle      *types.RequestLimitExceeded
		internal *types.InternalServerError
		apiErr   smithy.APIError
	)
	switch {
	case errors.As(err, &rnf):
		return fmt.Errorf("%w: table not found: %v", ErrUnavailable, err)
	case errors.As(err, &pte), errors.As(err, &rle), errors.As(err, &internal):
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	case errors.As(err, &apiErr) && (apiErr.ErrorCode() == "ThrottlingException" || apiErr.ErrorCode() == "ServiceUnavailable"):
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	// Network-level failures (no API error code at all) are also "unavailable".
	if !errors.As(err, &apiErr) {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return err
}
