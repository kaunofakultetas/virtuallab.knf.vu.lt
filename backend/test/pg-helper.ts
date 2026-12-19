// -----------------------------------------------------------
//  [*] Tests — throwaway PostgreSQL databases
//
//  Tests that need a real PostgreSQL read TEST_DATABASE_URL
//  (CI sets it from a service container). Each gets its own
//  database, dropped afterwards. Without the variable they
//  skip locally, but fail in CI, so a skip never passes
//  silently there.
//
//  Used by:
//    - test/migrate.test.ts, test/labnet-snapshot.test.ts,
//      test/labnet-push.test.ts, test/instance-lifecycle.test.ts
// -----------------------------------------------------------

import { randomBytes } from "node:crypto";
import pg from "pg";

const url = process.env.TEST_DATABASE_URL;
if (!url && process.env.CI) {
    throw new Error("TEST_DATABASE_URL must be set in CI");
}

// For test(name, { skip: noDatabase }, ...).
export const noDatabase: string | false = url ? false : "TEST_DATABASE_URL is not set";

export async function freshDatabase(): Promise<{ pool: pg.Pool; url: string; drop: () => Promise<void> }> {
    const name = `vl_t_${randomBytes(4).toString("hex")}`;
    const admin = new pg.Client({ connectionString: url });
    await admin.connect();
    await admin.query(`CREATE DATABASE ${name}`);
    await admin.end();
    const u = new URL(url!);
    u.pathname = `/${name}`;
    const pool = new pg.Pool({ connectionString: u.toString() });
    return {
        pool,
        url: u.toString(),
        drop: async () => {
            await pool.end();
            const a = new pg.Client({ connectionString: url });
            await a.connect();
            await a.query(`DROP DATABASE IF EXISTS ${name} WITH (FORCE)`);
            await a.end();
        },
    };
}
