package pgsql

// PostgreSQL backups run on Linux; Windows has no O_NOFOLLOW and O_NONBLOCK.
const oNoFollow, oNonBlock = 0, 0
