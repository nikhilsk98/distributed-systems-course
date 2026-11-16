package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"sort"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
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
	IDMode      string // "random" (default) or "counter"
	MaxIdleConn int    // idle HTTPS connections kept to DynamoDB
}

func dynamoConfigFromEnv() dynamoConfig {
	return dynamoConfig{
		Table:       getenv("DDB_TABLE", "shopping-carts"),
		Region:      getenv("AWS_REGION", "us-east-1"),
		Endpoint:    getenv("DDB_ENDPOINT", ""),
		CreateTable: getenv("DDB_CREATE_TABLE", "false") == "true",
		TTLDays:     envInt("CART_TTL_DAYS", 30),
		IDMode:      getenv("ID_MODE", "random"),
		MaxIdleConn: envInt("DDB_MAX_IDLE_CONNS", 100),
	}
}

// DynamoStore keeps one item per cart:
//
//	shopping_cart_id (N, partition key)
//	customer_id      (N)
//	items            (M)  product_id (as string) -> quantity (N)
//	created_at, updated_at (S, fixed-width RFC3339, microseconds)
//	expires_at       (N)  epoch seconds, DynamoDB TTL attribute
//
// Every cart endpoint is a single-item operation on the partition key:
// create = PutItem, get = GetItem, add item = UpdateItem. Customer history
// is a Query on the customer_created_idx GSI (keys-only projection).
type DynamoStore struct {
	client *dynamodb.Client
	table  string
	ttl    time.Duration
	idMode string
	stats  *ddbCounters
}

// historyIndex is the GSI used for GET /customers/{id}/shopping-carts.
const historyIndex = "customer_created_idx"

// counterKey is the partition key of the single id-counter item used by
// ID_MODE=counter. Cart ids start at 1, so 0 can never collide with a cart.
const counterKey int32 = 0

// tsLayout is fixed-width so created_at strings sort in time order inside
// the GSI. (RFC3339Nano trims trailing zeros, which breaks string order.)
const tsLayout = "2006-01-02T15:04:05.000000Z07:00"

// ddbCounters counts SDK retries so throttling the SDK hides from us
// (it retries with backoff before we ever see an error) is still visible.
type ddbCounters struct {
	retries, throttleRetries atomic.Int64
}

// countingRetryer wraps the standard retryer and counts every retry and
// whether the error that caused it was a throttle.
type countingRetryer struct {
	aws.RetryerV2
	c *ddbCounters
}

func (r countingRetryer) GetRetryToken(ctx context.Context, opErr error) (func(error) error, error) {
	r.c.retries.Add(1)
	if retry.IsErrorThrottles(retry.DefaultThrottles).IsErrorThrottle(opErr) == aws.TrueTernary {
		r.c.throttleRetries.Add(1)
	}
	return r.RetryerV2.GetRetryToken(ctx, opErr)
}

func NewDynamoStore(ctx context.Context, cfg dynamoConfig) (*DynamoStore, error) {
	counters := &ddbCounters{}
	// The SDK's HTTP client keeps 10 idle connections per host by default.
	// Under 100 concurrent requests the rest would be opened and torn down
	// (full TLS handshake each time), so size it like the MySQL pool.
	httpClient := awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) {
		t.MaxIdleConns = cfg.MaxIdleConn
		t.MaxIdleConnsPerHost = cfg.MaxIdleConn
	})
	opts := []func(*config.LoadOptions) error{
		config.WithRegion(cfg.Region),
		config.WithHTTPClient(httpClient),
		// Throttling and 5xx are retried by the SDK with exponential
		// backoff + jitter. 5 attempts, backoff capped at 1s, keeps the
		// worst case inside our 3s request deadline.
		config.WithRetryer(func() aws.Retryer {
			return countingRetryer{retry.NewStandard(func(o *retry.StandardOptions) {
				o.MaxAttempts = 5
				o.MaxBackoff = time.Second
			}), counters}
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
	if cfg.IDMode != "random" && cfg.IDMode != "counter" {
		return nil, fmt.Errorf("ID_MODE must be random or counter, got %q", cfg.IDMode)
	}
	log.Printf("dynamodb: table=%s id_mode=%s max_idle_conns=%d", cfg.Table, cfg.IDMode, cfg.MaxIdleConn)
	s := &DynamoStore{client: client, table: cfg.Table, ttl: time.Duration(cfg.TTLDays) * 24 * time.Hour,
		idMode: cfg.IDMode, stats: counters}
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
		TableName:   aws.String(s.table),
		BillingMode: types.BillingModePayPerRequest,
		AttributeDefinitions: []types.AttributeDefinition{
			{AttributeName: aws.String("shopping_cart_id"), AttributeType: types.ScalarAttributeTypeN},
			{AttributeName: aws.String("customer_id"), AttributeType: types.ScalarAttributeTypeN},
			{AttributeName: aws.String("created_at"), AttributeType: types.ScalarAttributeTypeS},
		},
		KeySchema: []types.KeySchemaElement{{AttributeName: aws.String("shopping_cart_id"), KeyType: types.KeyTypeHash}},
		// Same GSI as terraform/modules/dynamodb.
		GlobalSecondaryIndexes: []types.GlobalSecondaryIndex{{
			IndexName: aws.String(historyIndex),
			KeySchema: []types.KeySchemaElement{
				{AttributeName: aws.String("customer_id"), KeyType: types.KeyTypeHash},
				{AttributeName: aws.String("created_at"), KeyType: types.KeyTypeRange},
			},
			Projection: &types.Projection{ProjectionType: types.ProjectionTypeKeysOnly},
		}},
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

// nextID returns the id for a new cart.
//
// random (the design I kept): a random positive int32. Writes spread over
// every partition and there is no extra round trip.
//
// counter (what I tried first, kept for the partition-key experiment):
// UpdateItem ADD on one counter item gives 1, 2, 3, ... like MySQL's
// AUTO_INCREMENT. Every create in the whole system then writes the same
// item, so that one key is a hot spot, and each create costs two calls.
func (s *DynamoStore) nextID(ctx context.Context) (int32, error) {
	if s.idMode != "counter" {
		return rand.Int32N(1<<31-1) + 1, nil
	}
	out, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 aws.String(s.table),
		Key:                       map[string]types.AttributeValue{"shopping_cart_id": idAttr(counterKey)},
		UpdateExpression:          aws.String("ADD next_id :one"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":one": &types.AttributeValueMemberN{Value: "1"}},
		ReturnValues:              types.ReturnValueUpdatedNew,
	})
	if err != nil {
		return 0, classifyDynamo(err)
	}
	n, ok := out.Attributes["next_id"].(*types.AttributeValueMemberN)
	if !ok {
		return 0, errors.New("counter item has no next_id")
	}
	v, err := strconv.ParseInt(n.Value, 10, 32)
	if err != nil || v < 1 {
		return 0, fmt.Errorf("counter value %q out of range", n.Value)
	}
	return int32(v), nil
}

// CreateCart writes the cart with attribute_not_exists, so a collision is
// detected instead of silently overwriting someone's cart. With a few
// million carts out of 2^31 random ids a retry is rare.
func (s *DynamoStore) CreateCart(ctx context.Context, customerID int32) (Cart, error) {
	now := time.Now().UTC()
	ts := now.Format(tsLayout)
	for attempt := 0; attempt < 5; attempt++ {
		id, err := s.nextID(ctx)
		if err != nil {
			return Cart{}, err
		}
		_, err = s.client.PutItem(ctx, &dynamodb.PutItemInput{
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
			":now":  &types.AttributeValueMemberS{Value: time.Now().UTC().Format(tsLayout)},
		},
	})
	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		return ErrNotFound
	}
	return classifyDynamo(err)
}

// ListCustomerCarts queries the GSI newest first. GSIs only support
// eventually consistent reads, so a cart created a moment ago can be
// missing for a short time; tests/history_test.py measures how often.
func (s *DynamoStore) ListCustomerCarts(ctx context.Context, customerID int32, limit int) ([]CartSummary, error) {
	out, err := s.client.Query(ctx, &dynamodb.QueryInput{
		TableName:                 aws.String(s.table),
		IndexName:                 aws.String(historyIndex),
		KeyConditionExpression:    aws.String("customer_id = :c"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":c": &types.AttributeValueMemberN{Value: strconv.FormatInt(int64(customerID), 10)}},
		ScanIndexForward:          aws.Bool(false),
		Limit:                     aws.Int32(int32(limit)),
	})
	if err != nil {
		return nil, classifyDynamo(err)
	}
	res := make([]CartSummary, 0, len(out.Items))
	for _, it := range out.Items {
		c, err := decodeCart(it) // keys-only rows: id, customer, created_at
		if err != nil {
			return nil, err
		}
		res = append(res, CartSummary{ShoppingCartID: c.ShoppingCartID, CustomerID: c.CustomerID, CreatedAt: c.CreatedAt})
	}
	return res, nil
}

// IDMode is reported by /health so the test scripts can tell which
// task revision they are talking to.
func (s *DynamoStore) IDMode() string { return s.idMode }

// Counters returns SDK retry counts for /debug/pool.
func (s *DynamoStore) Counters() (retries, throttles int64) {
	return s.stats.retries.Load(), s.stats.throttleRetries.Load()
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
