package container

import "path"

// DatabaseCAFileName is where the operator puts the CA certificate of an
// external database, relative to the data folder (payram-core's
// database.DatabaseCAFileName; the installer copies it there). PayRam's
// connection verifies the server with it, and so do the updater's tools.
const DatabaseCAFileName = "tls/db-ca.crt"

// DatabaseCAPath is the CA certificate a container with this environment
// verifies its external database with: its PGSSLROOTCERT when set (pgx reads
// it), else the data folder's tls/db-ca.crt. The file may not exist.
func DatabaseCAPath(env []string) string {
	if ca := EnvValue(env, "PGSSLROOTCERT"); ca != "" {
		return path.Clean(ca)
	}
	return path.Join(DataDir(env), DatabaseCAFileName)
}
