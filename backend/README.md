Passwords can be hashed by running:

```bash
npm run hash-password -- --password "password123"
```

Create or reset a backend administrator by passing the password through the
environment:

```bash
read -s "ADMIN_PASSWORD?Admin password: "; printf '\n'
docker compose -f docker-compose.dev.yml exec \
	-e ADMIN_PASSWORD="$ADMIN_PASSWORD" \
	backend npm run create-admin -- --vu-id 12345678
unset ADMIN_PASSWORD
```

Replace `12345678` with the numeric VU ID. The command also promotes an existing
user with the same ID to `admin`.

Optional logging environment variables:

- `LOGGING_LOKI_URL`: when set, backend logs are also sent to Grafana Loki through the `pino-loki` transport (set this to your Loki host URL, e.g. `http://localhost:3100`).
- `LOGGING_LOKI_USER` / `LOGGING_LOKI_PASS`

## VMs and the lab network

Student VMs run on Incus (`src/incus.ts`), reached over its HTTPS API with a
client certificate restricted to the project `lab` (`INCUS_URL`,
`INCUS_CERT_DIR` with `client.crt`, `client.key` and the pinned `server.crt`).
The instance lifecycle is `src/controllers/instances.controller.ts`.

Each VM's network is switched by labnet (`/labnet`), which the backend keeps
in step with the database by pushing the whole policy over labnet's Unix
socket (`LABNET_SOCKET`, `src/labnet.ts`). A group of VMs (one owner, one lab
profile) has a slot, giving it `10.200.<slot>.0/24`; a VM's address, MAC, tap
and Incus name are derived from its slot, host number and id.

The database schema is `migrations/NNN_*.sql`, applied in order on boot
(`src/utils/migrate.ts`); a merged migration never changes.

Tests that need PostgreSQL read `TEST_DATABASE_URL`, and the Incus tests in
`test/incus.live.test.ts` read `INCUS_URL`/`INCUS_CERT_DIR`; both can point at
the scratch VM from `labnet/spike/scratch-vm.sh` (`up`, then `incus`).
