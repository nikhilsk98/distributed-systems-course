package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"
)

type mysqlConfig struct {
	Host, Port, User, Password, Database string
	SchemaPath                           string
	MaxOpen, MaxIdle                     int
	ConnMaxLifetime, ConnMaxIdleTime     time.Duration
}

func mysqlConfigFromEnv() mysqlConfig {
	return mysqlConfig{
		Host:       getenv("DB_HOST", "127.0.0.1"),
		Port:       getenv("DB_PORT", "3306"),
		User:       getenv("DB_USER", "cartapp"),
		Password:   os.Getenv("DB_PASSWORD"),
		Database:   getenv("DB_NAME", "carts"),
		SchemaPath: getenv("SCHEMA_PATH", "/app/schema.sql"),
		// Pool sizing, see notes/decisions.md:
		// db.t3.micro allows ~60 connections. Two tasks x 20 = 40 leaves
		// room for the admin client and RDS's own connections.
		MaxOpen: envInt("DB_MAX_OPEN_CONNS", 20),
		// Keep half warm so a burst doesn't pay TCP+TLS+auth on every request.
		MaxIdle: envInt("DB_MAX_IDLE_CONNS", 10),
		// Recycle connections well under MySQL's wait_timeout (8h) and so a
		// failover/DNS change is picked up within a few minutes.
		ConnMaxLifetime: time.Duration(envInt("DB_CONN_MAX_LIFETIME_SEC", 300)) * time.Second,
		// Drop idle extras after a minute so a quiet service gives
		// connections back to the small instance.
		ConnMaxIdleTime: time.Duration(envInt("DB_CONN_MAX_IDLE_SEC", 60)) * time.Second,
	}
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return def
}

// MySQLStore talks to MySQL through database/sql's connection pool.
type MySQLStore struct {
	db    *sql.DB
	ready atomic.Bool // set once the schema has been applied

	stmtCreate, stmtGet, stmtTouch, stmtUpsert, stmtHistory *sql.Stmt
}

func NewMySQLStore(cfg mysqlConfig) (*MySQLStore, error) {
	dc := mysql.NewConfig()
	dc.User, dc.Passwd, dc.DBName = cfg.User, cfg.Password, cfg.Database
	dc.Net, dc.Addr = "tcp", net.JoinHostPort(cfg.Host, cfg.Port)
	dc.ParseTime = true
	dc.Loc = time.UTC
	// Dial / read / write timeouts so a dead DB fails fast instead of
	// hanging a request until the client gives up.
	dc.Timeout = 3 * time.Second
	dc.ReadTimeout = 5 * time.Second
	dc.WriteTimeout = 5 * time.Second
	// "Rows matched" instead of "rows changed", so touching a cart in the
	// same microsecond still reports 1 row and we don't return a false 404.
	dc.ClientFoundRows = true
	// Real server-side prepared statements (no client-side interpolation).
	dc.InterpolateParams = false

	db, err := sql.Open("mysql", dc.FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(cfg.MaxOpen)
	db.SetMaxIdleConns(cfg.MaxIdle)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
	log.Printf("mysql pool: max_open=%d max_idle=%d max_lifetime=%s max_idle_time=%s",
		cfg.MaxOpen, cfg.MaxIdle, cfg.ConnMaxLifetime, cfg.ConnMaxIdleTime)

	s := &MySQLStore{db: db}
	// The HTTP server starts right away. Until the DB is reachable and the
	// schema is applied, handlers answer 503 instead of crashing the task.
	go s.initLoop(cfg.SchemaPath)
	return s, nil
}

func (s *MySQLStore) initLoop(schemaPath string) {
	backoff := time.Second
	for {
		err := s.migrate(schemaPath)
		if err == nil {
			s.ready.Store(true)
			log.Printf("mysql: schema applied, ready")
			return
		}
		log.Printf("mysql: init failed (retrying in %s): %v", backoff, err)
		time.Sleep(backoff)
		if backoff < 10*time.Second {
			backoff *= 2
		}
	}
}

func (s *MySQLStore) migrate(schemaPath string) error {
	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		return fmt.Errorf("read schema: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, stmt := range splitSQL(string(raw)) {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("apply schema: %w", err)
		}
	}
	// Prepare the hot statements once. database/sql re-prepares them
	// lazily on each pooled connection, so after warm-up every call is a
	// single execute round trip instead of prepare+execute+close.
	prep := func(q string) (*sql.Stmt, error) { return s.db.PrepareContext(ctx, q) }
	if s.stmtCreate, err = prep(`INSERT INTO carts (customer_id) VALUES (?)`); err != nil {
		return err
	}
	if s.stmtGet, err = prep(`
		SELECT c.cart_id, c.customer_id, c.created_at, c.updated_at, i.product_id, i.quantity
		FROM carts c
		LEFT JOIN cart_items i ON i.cart_id = c.cart_id
		WHERE c.cart_id = ?
		ORDER BY i.product_id`); err != nil {
		return err
	}
	if s.stmtTouch, err = prep(`UPDATE carts SET updated_at = CURRENT_TIMESTAMP(6) WHERE cart_id = ?`); err != nil {
		return err
	}
	if s.stmtUpsert, err = prep(`
		INSERT INTO cart_items (cart_id, product_id, quantity) VALUES (?, ?, ?) AS new
		ON DUPLICATE KEY UPDATE quantity = cart_items.quantity + new.quantity,
		                        updated_at = CURRENT_TIMESTAMP(6)`); err != nil {
		return err
	}
	// Customer history. idx_carts_customer_created is (customer_id,
	// created_at) and InnoDB secondary indexes carry the primary key, so this
	// is an index-only backward range scan: no filesort, no table lookups.
	if s.stmtHistory, err = prep(`
		SELECT cart_id, customer_id, created_at FROM carts
		WHERE customer_id = ?
		ORDER BY created_at DESC, cart_id DESC
		LIMIT ?`); err != nil {
		return err
	}
	return nil
}

// splitSQL splits the schema file on ';' after dropping "--" comments.
// Good enough for our DDL, which has no semicolons inside strings.
func splitSQL(raw string) []string {
	var b strings.Builder
	for _, line := range strings.Split(raw, "\n") {
		if i := strings.Index(line, "--"); i >= 0 {
			line = line[:i]
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	var out []string
	for _, part := range strings.Split(b.String(), ";") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (s *MySQLStore) Name() string { return "mysql" }
func (s *MySQLStore) Close() error { return s.db.Close() }

func (s *MySQLStore) Ping(ctx context.Context) error {
	if !s.ready.Load() {
		return ErrUnavailable
	}
	if err := s.db.PingContext(ctx); err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return nil
}

func (s *MySQLStore) CreateCart(ctx context.Context, customerID int32) (Cart, error) {
	if !s.ready.Load() {
		return Cart{}, ErrUnavailable
	}
	res, err := s.stmtCreate.ExecContext(ctx, customerID)
	if err != nil {
		return Cart{}, classifyMySQL(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Cart{}, err
	}
	now := time.Now().UTC()
	return Cart{ShoppingCartID: int32(id), CustomerID: customerID, Items: []Item{}, CreatedAt: now, UpdatedAt: now}, nil
}

// GetCart reads the cart and all its items in one LEFT JOIN query.
func (s *MySQLStore) GetCart(ctx context.Context, id int32, _ ReadOptions) (Cart, error) {
	if !s.ready.Load() {
		return Cart{}, ErrUnavailable
	}
	rows, err := s.stmtGet.QueryContext(ctx, id)
	if err != nil {
		return Cart{}, classifyMySQL(err)
	}
	defer rows.Close()

	var cart Cart
	found := false
	for rows.Next() {
		var pid, qty sql.NullInt32
		if err := rows.Scan(&cart.ShoppingCartID, &cart.CustomerID, &cart.CreatedAt, &cart.UpdatedAt, &pid, &qty); err != nil {
			return Cart{}, classifyMySQL(err)
		}
		found = true
		if pid.Valid { // LEFT JOIN gives one NULL row for an empty cart
			cart.Items = append(cart.Items, Item{ProductID: pid.Int32, Quantity: qty.Int32})
		}
	}
	if err := rows.Err(); err != nil {
		return Cart{}, classifyMySQL(err)
	}
	if !found {
		return Cart{}, ErrNotFound
	}
	return cart, nil
}

func (s *MySQLStore) ListCustomerCarts(ctx context.Context, customerID int32, limit int) ([]CartSummary, error) {
	if !s.ready.Load() {
		return nil, ErrUnavailable
	}
	rows, err := s.stmtHistory.QueryContext(ctx, customerID, limit)
	if err != nil {
		return nil, classifyMySQL(err)
	}
	defer rows.Close()
	out := []CartSummary{}
	for rows.Next() {
		var c CartSummary
		if err := rows.Scan(&c.ShoppingCartID, &c.CustomerID, &c.CreatedAt); err != nil {
			return nil, classifyMySQL(err)
		}
		out = append(out, c)
	}
	return out, classifyMySQL(rows.Err())
}

// PoolStats exposes database/sql's pool counters for /debug/pool.
func (s *MySQLStore) PoolStats() sql.DBStats { return s.db.Stats() }

// SetPool resizes the pool at runtime (used by the ramp test to try other
// pool sizes without redeploying the task).
func (s *MySQLStore) SetPool(maxOpen, maxIdle int) {
	if maxOpen > 0 {
		s.db.SetMaxOpenConns(maxOpen)
	}
	if maxIdle > 0 {
		s.db.SetMaxIdleConns(maxIdle)
	}
	log.Printf("mysql pool resized: max_open=%d max_idle=%d", maxOpen, maxIdle)
}

// ServerStatus reads the server-side view of connections. It needs a pool
// connection itself, so the ramp test only calls it before and after a
// level, never while the pool is saturated.
func (s *MySQLStore) ServerStatus(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	var maxConn string
	if err := s.db.QueryRowContext(ctx, "SELECT @@max_connections").Scan(&maxConn); err != nil {
		return nil, err
	}
	out["max_connections"] = maxConn
	rows, err := s.db.QueryContext(ctx, "SHOW GLOBAL STATUS WHERE Variable_name IN "+
		"('Threads_connected','Threads_running','Max_used_connections','Connections','Aborted_connects','Innodb_row_lock_waits','Innodb_row_lock_time')")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// AddItem runs in one transaction:
//  1. UPDATE carts ... WHERE cart_id = ?  -> 0 rows means 404. It also takes
//     the cart's row lock, so concurrent adds to the same cart queue up
//     here in a fixed order (cart row, then item row) and can't deadlock.
//  2. INSERT ... ON DUPLICATE KEY UPDATE quantity = quantity + new.quantity
//     -> atomic upsert, no read-modify-write in Go, no lost updates.
func (s *MySQLStore) AddItem(ctx context.Context, id, productID, qty int32) error {
	if !s.ready.Load() {
		return ErrUnavailable
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return classifyMySQL(err)
	}
	defer tx.Rollback() // no-op after Commit

	res, err := tx.StmtContext(ctx, s.stmtTouch).ExecContext(ctx, id)
	if err != nil {
		return classifyMySQL(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.StmtContext(ctx, s.stmtUpsert).ExecContext(ctx, id, productID, qty); err != nil {
		return classifyMySQL(err)
	}
	return classifyMySQL(tx.Commit())
}

// classifyMySQL decides whether an error means "DB unreachable" (503) or
// something else (500).
func classifyMySQL(err error) error {
	if err == nil {
		return nil
	}
	var netErr net.Error
	var myErr *mysql.MySQLError
	switch {
	case errors.Is(err, driver.ErrBadConn), errors.Is(err, mysql.ErrInvalidConn),
		errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr):
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	case errors.As(err, &myErr):
		switch myErr.Number {
		case 1040, // too many connections
			1205,                   // lock wait timeout
			1213,                   // deadlock (caller can retry)
			2002, 2003, 2006, 2013: // can't connect / server gone away / lost connection
			return fmt.Errorf("%w: %v", ErrUnavailable, err)
		case 1452: // FK violation: cart vanished between our UPDATE and INSERT
			return ErrNotFound
		}
	}
	return err
}
