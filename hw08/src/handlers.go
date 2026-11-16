package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
)

// APIError matches the Error schema in api.yaml.
type APIError struct {
	Error   string `json:"error"`
	Message string `json:"message"`
	Details string `json:"details,omitempty"`
}

// Request bodies. Pointers let us tell "missing" apart from "0".
type createCartRequest struct {
	CustomerID *int64 `json:"customer_id"`
}

type addItemRequest struct {
	ProductID *int64 `json:"product_id"`
	Quantity  *int64 `json:"quantity"`
}

const (
	maxInt32 = 1<<31 - 1
	// Cap a single add so repeated adds can't overflow an INT column.
	maxQuantityPerRequest = 10000
	// Every DB call gets its own deadline so a slow database turns into
	// a 503 instead of a hung request.
	dbTimeout = 3 * time.Second
)

type server struct {
	store Store
}

func (s *server) routes(r *gin.Engine) {
	r.GET("/health", s.health)
	r.POST("/shopping-carts", s.createCart)
	r.GET("/shopping-carts/:id", s.getCart)
	r.POST("/shopping-carts/:id/items", s.addItem)
	r.GET("/customers/:id/shopping-carts", s.customerCarts)
}

// GET /customers/:id/shopping-carts?limit=20
// Cart history for one customer, newest first.
func (s *server) customerCarts(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		badRequest(c, "Invalid customer ID", "customerId must be a positive int32")
		return
	}
	limit := 20
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			badRequest(c, "limit must be between 1 and 100", "")
			return
		}
		limit = n
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), dbTimeout)
	defer cancel()
	carts, err := s.store.ListCustomerCarts(ctx, id, limit)
	if err != nil {
		s.storeError(c, "customer carts", err)
		return
	}
	if carts == nil {
		carts = []CartSummary{}
	}
	c.JSON(http.StatusOK, gin.H{"customer_id": id, "shopping_carts": carts})
}

func (s *server) health(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unhealthy", "backend": s.store.Name(), "error": err.Error()})
		return
	}
	body := gin.H{"status": "ok", "backend": s.store.Name()}
	if m, ok := s.store.(interface{ IDMode() string }); ok {
		body["id_mode"] = m.IDMode()
	}
	c.JSON(http.StatusOK, body)
}

// POST /shopping-carts
func (s *server) createCart(c *gin.Context) {
	var req createCartRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "Invalid request body", err.Error())
		return
	}
	if req.CustomerID == nil || *req.CustomerID < 1 || *req.CustomerID > maxInt32 {
		badRequest(c, "customer_id is required and must be a positive int32", "")
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), dbTimeout)
	defer cancel()
	cart, err := s.store.CreateCart(ctx, int32(*req.CustomerID))
	if err != nil {
		s.storeError(c, "create cart", err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"shopping_cart_id": cart.ShoppingCartID})
}

// GET /shopping-carts/:id
func (s *server) getCart(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		badRequest(c, "Invalid shopping cart ID", "shoppingCartId must be a positive int32")
		return
	}
	opts := ReadOptions{Consistent: defaultConsistentRead}
	if h := c.GetHeader("X-Consistent-Read"); h != "" {
		opts.Consistent = h == "true"
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), dbTimeout)
	defer cancel()
	cart, err := s.store.GetCart(ctx, id, opts)
	if err != nil {
		s.storeError(c, "get cart", err)
		return
	}
	if cart.Items == nil {
		cart.Items = []Item{}
	}
	c.JSON(http.StatusOK, cart)
}

// POST /shopping-carts/:id/items
func (s *server) addItem(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		badRequest(c, "Invalid shopping cart ID", "shoppingCartId must be a positive int32")
		return
	}
	var req addItemRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "Invalid request body", err.Error())
		return
	}
	if req.ProductID == nil || *req.ProductID < 1 || *req.ProductID > maxInt32 {
		badRequest(c, "product_id is required and must be a positive int32", "")
		return
	}
	if req.Quantity == nil || *req.Quantity < 1 || *req.Quantity > maxQuantityPerRequest {
		badRequest(c, "quantity is required and must be between 1 and 10000", "")
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), dbTimeout)
	defer cancel()
	if err := s.store.AddItem(ctx, id, int32(*req.ProductID), int32(*req.Quantity)); err != nil {
		s.storeError(c, "add item", err)
		return
	}
	c.Status(http.StatusNoContent)
}

func parseID(raw string) (int32, bool) {
	id, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || id < 1 {
		return 0, false
	}
	return int32(id), true
}

func badRequest(c *gin.Context, msg, details string) {
	c.JSON(http.StatusBadRequest, APIError{Error: "INVALID_INPUT", Message: msg, Details: details})
}

// storeError turns backend errors into the right status code.
func (s *server) storeError(c *gin.Context, op string, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		c.JSON(http.StatusNotFound, APIError{Error: "NOT_FOUND", Message: "Shopping cart not found"})
	case errors.Is(err, ErrUnavailable), errors.Is(err, context.DeadlineExceeded):
		log.Printf("backend=%s op=%q unavailable: %v", s.store.Name(), op, err)
		c.JSON(http.StatusServiceUnavailable, APIError{Error: "SERVICE_UNAVAILABLE", Message: "Database is temporarily unavailable, please retry"})
	default:
		log.Printf("backend=%s op=%q error: %v", s.store.Name(), op, err)
		c.JSON(http.StatusInternalServerError, APIError{Error: "INTERNAL_SERVER_ERROR", Message: "An unexpected server error occurred"})
	}
}
