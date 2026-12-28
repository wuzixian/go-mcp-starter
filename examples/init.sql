-- Demo schema and seed data for go-mcp-starter's read-only query_postgres tool.
-- Executed automatically on first PostgreSQL container initialization.

CREATE TABLE IF NOT EXISTS customers (
    id          BIGSERIAL PRIMARY KEY,
    name        TEXT        NOT NULL,
    email       TEXT        NOT NULL UNIQUE,
    country     TEXT        NOT NULL,
    tier        TEXT        NOT NULL CHECK (tier IN ('free', 'pro', 'enterprise')),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS orders (
    id           BIGSERIAL PRIMARY KEY,
    customer_id  BIGINT         NOT NULL REFERENCES customers(id),
    order_number TEXT           NOT NULL UNIQUE,
    status       TEXT           NOT NULL CHECK (status IN ('pending', 'paid', 'shipped', 'refunded')),
    amount_cents INTEGER        NOT NULL CHECK (amount_cents >= 0),
    currency     CHAR(3)        NOT NULL DEFAULT 'USD',
    ordered_at   TIMESTAMPTZ    NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_orders_customer_id ON orders(customer_id);
CREATE INDEX IF NOT EXISTS idx_orders_status ON orders(status);
CREATE INDEX IF NOT EXISTS idx_orders_ordered_at ON orders(ordered_at DESC);

INSERT INTO customers (id, name, email, country, tier, created_at) VALUES
    (1, 'Alice Chen',     'alice.chen@example.com',     'US', 'enterprise', '2026-01-15T09:00:00Z'),
    (2, 'Bob Martinez',   'bob.martinez@example.com',   'DE', 'pro',        '2026-02-04T14:30:00Z'),
    (3, 'Carol Okafor',   'carol.okafor@example.com',   'GB', 'enterprise', '2026-03-10T11:15:00Z'),
    (4, 'David Kim',      'david.kim@example.com',      'SG', 'pro',        '2026-04-22T06:45:00Z'),
    (5, 'Eva Lindqvist',  'eva.lindqvist@example.com',  'SE', 'free',       '2026-06-01T16:20:00Z'),
    (6, 'Frank Patel',    'frank.patel@example.com',    'CA', 'pro',        '2026-07-19T19:10:00Z')
ON CONFLICT (id) DO NOTHING;

INSERT INTO orders (id, customer_id, order_number, status, amount_cents, currency, ordered_at) VALUES
    (101, 1, 'ORD-2026-0101', 'shipped',  249000, 'USD', '2026-10-02T10:15:00Z'),
    (102, 1, 'ORD-2026-0102', 'paid',     189000, 'USD', '2026-11-11T08:40:00Z'),
    (103, 2, 'ORD-2026-0103', 'shipped',   49900, 'EUR', '2026-10-18T13:05:00Z'),
    (104, 2, 'ORD-2026-0104', 'refunded',  19900, 'EUR', '2026-11-01T17:22:00Z'),
    (105, 3, 'ORD-2026-0105', 'shipped',  320000, 'GBP', '2026-10-25T09:50:00Z'),
    (106, 3, 'ORD-2026-0106', 'pending',  150000, 'GBP', '2026-12-10T12:00:00Z'),
    (107, 4, 'ORD-2026-0107', 'paid',      89000, 'USD', '2026-11-28T04:30:00Z'),
    (108, 5, 'ORD-2026-0108', 'paid',       9900, 'EUR', '2026-12-03T15:10:00Z'),
    (109, 6, 'ORD-2026-0109', 'shipped',   64500, 'CAD', '2026-12-14T20:05:00Z'),
    (110, 1, 'ORD-2026-0110', 'pending',  112000, 'USD', '2026-12-20T11:45:00Z')
ON CONFLICT (id) DO NOTHING;

SELECT setval(pg_get_serial_sequence('customers', 'id'), COALESCE((SELECT MAX(id) FROM customers), 1));
SELECT setval(pg_get_serial_sequence('orders', 'id'), COALESCE((SELECT MAX(id) FROM orders), 1));

-- Provision a least-privilege read-only role for the MCP server (defense-in-depth).
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mcp_readonly') THEN
        CREATE ROLE mcp_readonly LOGIN PASSWORD 'mcp_readonly_pass';
    END IF;
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO mcp_readonly', current_database());
END
$$;

GRANT USAGE ON SCHEMA public TO mcp_readonly;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO mcp_readonly;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO mcp_readonly;
