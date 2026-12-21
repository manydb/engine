#!/usr/bin/env bash
# Loads the documentation demo data ("shop") into the compose test databases. Re-runnable.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
docker exec -i manydb-test-postgres-1 psql -U manydb -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname = 'shop'" | grep -q 1 || docker exec -i manydb-test-postgres-1 psql -U manydb -d postgres -c "CREATE DATABASE shop" >/dev/null
docker exec -i manydb-test-postgres-1 psql -U manydb -d shop -v ON_ERROR_STOP=1 -q < "$here/seed/postgres-shop.sql"
docker exec -i manydb-test-mysql-1 mysql -uroot -proot < "$here/seed/mysql-shop.sql" 2>/dev/null
docker exec -i manydb-test-redis-1 redis-cli -a manydb --no-auth-warning < "$here/seed/redis-shop.txt" >/dev/null
docker exec -i manydb-test-mongo-1 mongosh -u manydb -p manydb --authenticationDatabase admin --quiet shop < "$here/seed/mongo-shop.js" >/dev/null
echo "seeded: postgres shop, mysql shop, redis, mongo shop"
