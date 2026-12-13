package app

// The only file that names a PostgreSQL driver. Everything else uses the
// standard database/sql interface, so swapping drivers means changing this file.
import _ "github.com/jackc/pgx/v5/stdlib"

const driverName = "pgx"
