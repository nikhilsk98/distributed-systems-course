package main

import (
	"context"
	"errors"
	"math/rand/v2"
	"sort"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// ProbeRequest configures one server-side consistency probe run.
//
// Kind "update": bump a version number on an existing item, then read it.
// Kind "insert": write a brand-new item, then read it (stale = not found).
type ProbeRequest struct {
	Iterations     int    `json:"iterations"`
	Consistent     bool   `json:"consistent"`
	Kind           string `json:"kind"`
	Keys           int    `json:"keys"`             // update: rotate over this many items
	PollIntervalUS int    `json:"poll_interval_us"` // sleep between re-reads when stale
	MaxWaitMS      int    `json:"max_wait_ms"`      // give up on one iteration after this
}

type StaleEvent struct {
	Iteration   int     `json:"iteration"`
	Key         int32   `json:"key"`
	Polls       int     `json:"polls"`        // extra reads until the write was visible
	ConvergedUS int64   `json:"converged_us"` // write ack -> first fresh read
	Converged   bool    `json:"converged"`
	FirstReadUS float64 `json:"first_read_us"` // latency of the stale read itself
}

type ProbeResult struct {
	Request          ProbeRequest `json:"request"`
	Iterations       int          `json:"iterations"`
	Stale            int          `json:"stale"`
	StaleRate        float64      `json:"stale_rate"`
	NeverConverged   int          `json:"never_converged"`
	MaxConvergenceUS int64        `json:"max_convergence_us"`
	Events           []StaleEvent `json:"stale_events"`
	WriteUS          Percentiles  `json:"write_latency_us"`
	ReadUS           Percentiles  `json:"first_read_latency_us"`
	GapUS            Percentiles  `json:"write_ack_to_read_start_us"`
	Errors           int          `json:"errors"`
	StartedAt        time.Time    `json:"started_at"`
	ElapsedMS        int64        `json:"elapsed_ms"`
}

type Percentiles struct {
	Mean float64 `json:"mean"`
	P50  float64 `json:"p50"`
	P95  float64 `json:"p95"`
	P99  float64 `json:"p99"`
	Max  float64 `json:"max"`
}

func percentiles(v []float64) Percentiles {
	if len(v) == 0 {
		return Percentiles{}
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	q := func(p float64) float64 { return s[int(p*float64(len(s)-1)+0.5)] }
	sum := 0.0
	for _, x := range s {
		sum += x
	}
	return Percentiles{Mean: sum / float64(len(s)), P50: q(0.50), P95: q(0.95), P99: q(0.99), Max: s[len(s)-1]}
}

// Probe writes and then reads back immediately inside the service, so the
// gap between the write being acknowledged and the read being sent is a
// few microseconds instead of an HTTP round trip. Probe items use ids from
// a reserved range far away from carts and carry a 1-hour TTL.
func (s *DynamoStore) Probe(ctx context.Context, req ProbeRequest) (ProbeResult, error) {
	if req.Kind != "update" && req.Kind != "insert" {
		return ProbeResult{}, errors.New(`kind must be "update" or "insert"`)
	}
	if req.Keys <= 0 {
		req.Keys = 20
	}
	if req.MaxWaitMS <= 0 {
		req.MaxWaitMS = 2000
	}
	res := ProbeResult{Request: req, StartedAt: time.Now().UTC(), Events: []StaleEvent{}}
	expires := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	run := rand.Int32N(1 << 20)

	// Probe ids: negative numbers, so they can never be a cart id (carts
	// are >= 1, the id counter is 0) and never show up in the history GSI.
	key := func(i int) int32 {
		if req.Kind == "update" {
			return -(run*100 + int32(i%req.Keys) + 1)
		}
		return -(1<<30 + rand.Int32N(1<<29))
	}
	readVersion := func(k int32) (int64, bool, float64, error) {
		t := time.Now()
		out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
			TableName:            aws.String(s.table),
			Key:                  map[string]types.AttributeValue{"shopping_cart_id": idAttr(k)},
			ConsistentRead:       aws.Bool(req.Consistent),
			ProjectionExpression: aws.String("probe_v"),
		})
		us := float64(time.Since(t).Microseconds())
		if err != nil {
			return 0, false, us, err
		}
		n, ok := out.Item["probe_v"].(*types.AttributeValueMemberN)
		if !ok {
			return 0, false, us, nil
		}
		v, _ := strconv.ParseInt(n.Value, 10, 64)
		return v, true, us, nil
	}

	var writes, reads, gaps []float64
	for i := 0; i < req.Iterations; i++ {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		k := key(i)
		tw := time.Now()
		var want int64 = 1
		if req.Kind == "update" {
			out, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
				TableName:        aws.String(s.table),
				Key:              map[string]types.AttributeValue{"shopping_cart_id": idAttr(k)},
				UpdateExpression: aws.String("ADD probe_v :one SET expires_at = :exp"),
				ExpressionAttributeValues: map[string]types.AttributeValue{
					":one": &types.AttributeValueMemberN{Value: "1"},
					":exp": &types.AttributeValueMemberN{Value: expires},
				},
				ReturnValues: types.ReturnValueUpdatedNew,
			})
			if err != nil {
				res.Errors++
				continue
			}
			want, _ = strconv.ParseInt(out.Attributes["probe_v"].(*types.AttributeValueMemberN).Value, 10, 64)
		} else {
			_, err := s.client.PutItem(ctx, &dynamodb.PutItemInput{
				TableName: aws.String(s.table),
				Item: map[string]types.AttributeValue{
					"shopping_cart_id": idAttr(k),
					"probe_v":          &types.AttributeValueMemberN{Value: "1"},
					"expires_at":       &types.AttributeValueMemberN{Value: expires},
				},
			})
			if err != nil {
				res.Errors++
				continue
			}
		}
		ack := time.Now()
		writes = append(writes, float64(ack.Sub(tw).Microseconds()))

		gaps = append(gaps, float64(time.Since(ack).Nanoseconds())/1000)
		got, found, rus, err := readVersion(k)
		if err != nil {
			res.Errors++
			continue
		}
		reads = append(reads, rus)
		res.Iterations++
		if found && got >= want {
			continue
		}
		// Stale: keep re-reading until the write shows up.
		ev := StaleEvent{Iteration: i, Key: k, FirstReadUS: rus}
		deadline := ack.Add(time.Duration(req.MaxWaitMS) * time.Millisecond)
		for time.Now().Before(deadline) {
			if req.PollIntervalUS > 0 {
				time.Sleep(time.Duration(req.PollIntervalUS) * time.Microsecond)
			}
			ev.Polls++
			got, found, _, err = readVersion(k)
			if err == nil && found && got >= want {
				ev.Converged = true
				break
			}
		}
		ev.ConvergedUS = time.Since(ack).Microseconds()
		res.Stale++
		if !ev.Converged {
			res.NeverConverged++
		} else if ev.ConvergedUS > res.MaxConvergenceUS {
			res.MaxConvergenceUS = ev.ConvergedUS
		}
		res.Events = append(res.Events, ev)
	}
	if res.Iterations > 0 {
		res.StaleRate = float64(res.Stale) / float64(res.Iterations)
	}
	res.WriteUS, res.ReadUS, res.GapUS = percentiles(writes), percentiles(reads), percentiles(gaps)
	res.ElapsedMS = time.Since(res.StartedAt).Milliseconds()
	return res, nil
}
