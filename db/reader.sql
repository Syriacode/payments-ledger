-- A Postgres user that can only READ the ledger. Claude Code's MCP server logs in as this user.
CREATE ROLE ledger_reader LOGIN PASSWORD 'reader'; -- local development only
GRANT CONNECT ON DATABASE ledger TO ledger_reader;
GRANT USAGE ON SCHEMA public TO ledger_reader;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO ledger_reader;
-- tables created later (after a reset) are readable too
ALTER DEFAULT PRIVILEGES FOR ROLE ledger IN SCHEMA public GRANT SELECT ON TABLES TO ledger_reader;
