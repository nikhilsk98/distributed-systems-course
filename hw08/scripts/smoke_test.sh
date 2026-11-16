#!/usr/bin/env bash
# Quick functional check of the three cart endpoints and their error codes.
# Usage: scripts/smoke_test.sh http://host:port
set -u
B=${1:?base url}
J='content-type: application/json'
req() { curl -s -w "  [%{http_code}]\n" "$@"; }

echo "== $B"
req "$B/health"
ID=$(curl -s -XPOST "$B/shopping-carts" -H "$J" -d '{"customer_id":42}' | python3 -c 'import sys,json;print(json.load(sys.stdin)["shopping_cart_id"])')
echo "created cart $ID"
echo "-- add product 7 x2, product 7 x3 (upsert -> 5), product 3 x1 (expect 204s)"
req -XPOST "$B/shopping-carts/$ID/items" -H "$J" -d '{"product_id":7,"quantity":2}'
req -XPOST "$B/shopping-carts/$ID/items" -H "$J" -d '{"product_id":7,"quantity":3}'
req -XPOST "$B/shopping-carts/$ID/items" -H "$J" -d '{"product_id":3,"quantity":1}'
echo "-- get cart (expect 200, product 3 qty 1, product 7 qty 5)"
req "$B/shopping-carts/$ID"
echo "-- missing cart (expect 404, 404)"
req "$B/shopping-carts/2147483000"
req -XPOST "$B/shopping-carts/2147483000/items" -H "$J" -d '{"product_id":3,"quantity":1}'
echo "-- bad input (expect 400s)"
req -XPOST "$B/shopping-carts" -H "$J" -d '{"customer_id":0}'
req -XPOST "$B/shopping-carts" -H "$J" -d '{}'
req -XPOST "$B/shopping-carts" -H "$J" -d '{"customer_id":"1; DROP TABLE carts"}'
req -XPOST "$B/shopping-carts" -H "$J" -d 'not json'
req -XPOST "$B/shopping-carts/$ID/items" -H "$J" -d '{"product_id":3}'
req -XPOST "$B/shopping-carts/$ID/items" -H "$J" -d '{"product_id":3,"quantity":0}'
req -XPOST "$B/shopping-carts/$ID/items" -H "$J" -d '{"product_id":3,"quantity":99999}'
req "$B/shopping-carts/abc"
req "$B/shopping-carts/-1"
req "$B/shopping-carts/99999999999"
