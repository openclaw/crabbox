export function postgresTestDatabase(): URL {
  // GitHub Actions assigns a free host port; local runs keep the existing default.
  const port = process.env.CRABBOX_TEST_POSTGRES_PORT ?? "55432";
  if (!/^[1-9][0-9]{0,4}$/.test(port) || Number(port) > 65535) {
    throw new Error("CRABBOX_TEST_POSTGRES_PORT must be a valid PostgreSQL fixture port");
  }
  // Never use an ambient DATABASE_URL: only the port of the loopback test service varies.
  const database = new URL("postgresql://127.0.0.1:" + port + "/crabbox_recovery_test");
  database.username = "crabbox_test";
  database.password = "crabbox-test-only";
  return database;
}
