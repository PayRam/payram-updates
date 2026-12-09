package dbexec

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// DockerPGExecutor runs PostgreSQL client tools inside the PayRam container
// (docker exec), for the database bundled in that container. No host
// PostgreSQL tools are used.
type DockerPGExecutor struct {
	// Runner runs docker; nil means OSRunner.
	Runner    Runner
	Logger    Logger
	DockerBin string // defaults to "docker"
}

// NewDockerPGExecutor creates a new DockerPGExecutor.
func NewDockerPGExecutor(runner Runner, logger Logger) *DockerPGExecutor {
	if logger == nil {
		logger = &noopLogger{}
	}
	if runner == nil {
		runner = OSRunner{}
	}
	return &DockerPGExecutor{Runner: runner, Logger: logger, DockerBin: "docker"}
}

func (e *DockerPGExecutor) checkTarget(db DBContext) error {
	if db.Mode != DBModeInContainer {
		return &DBError{
			Code:    ErrCodeInvalidConfig,
			Message: "DockerPGExecutor can only be used with in-container databases",
		}
	}
	if db.ContainerName == "" {
		return &DBError{
			Code:    ErrCodeContainerNotFound,
			Message: "container name is required for in-container database operations",
		}
	}
	return nil
}

// toolCommand builds the docker exec invocation of one client tool:
//   - AccessPeer: `docker exec [-i] -u postgres <container> <tool> ...`. The
//     tool runs as the postgres OS user and reaches the database over the
//     local socket; no password exists anywhere in the command or its
//     environment.
//   - otherwise: `docker exec [-i] [-e PGPASSWORD] <container> <tool> ...`.
//     The password travels in the docker client's environment, never in argv.
func (e *DockerPGExecutor) toolCommand(db DBContext, tool string, withStdin bool, args ...string) Command {
	argv := []string{"exec"}
	if withStdin {
		argv = append(argv, "-i")
	}
	if db.Access == AccessPeer {
		argv = append(argv, "-u", peerUser, db.ContainerName, tool)
		argv = append(argv, args...)
		return Command{Name: e.dockerBin(), Args: argv, Env: ClientEnv("", "")}
	}
	if db.Creds.Password != "" {
		argv = append(argv, "-e", "PGPASSWORD")
	}
	argv = append(argv, db.ContainerName, tool)
	argv = append(argv, args...)
	return Command{Name: e.dockerBin(), Args: argv, Env: ClientEnv(db.Creds.Password, "")}
}

// withAccess settles how the tools log in to the bundled database, once per
// operation, and returns db with Access set. A caller that set Access keeps
// it. Otherwise the peer login is tried first (SELECT 1 as the postgres OS
// user over the local socket): it works on v3.14 and later, where the
// database password is random and kept in a file, and on every earlier
// container whose PostgreSQL accepts local connections from its own OS user
// (trust or peer). Only when it does not work (no postgres user, no local
// socket) does the configured password login stay in use, so a container
// from before v3.14 is still backed up the way it always was.
//
// The answer is not remembered between operations: a container name can be
// recreated with another version while the updater runs.
func (e *DockerPGExecutor) withAccess(ctx context.Context, db DBContext) DBContext {
	if db.Mode != DBModeInContainer || db.ContainerName == "" || db.Access != AccessAuto {
		return db
	}
	peer := db
	peer.Access = AccessPeer
	out, err := runQuery(ctx, e, peer, "SELECT 1")
	if err == nil && strings.TrimSpace(out) == "1" {
		e.logger().Printf("Database login: the postgres user over the container's local socket (no password)")
		return peer
	}
	e.logger().Printf("Database login: the local socket login did not work (%s); using the configured user and password", describeProbeFailure(err))
	return db
}

func describeProbeFailure(err error) string {
	if err == nil {
		return "unexpected answer"
	}
	return TruncateOutput([]byte(messageOf(err)))
}

func (e *DockerPGExecutor) where(db DBContext) string {
	return fmt.Sprintf("inside container %s", db.ContainerName)
}

func (e *DockerPGExecutor) runner() Runner {
	if e.Runner == nil {
		return OSRunner{}
	}
	return e.Runner
}

func (e *DockerPGExecutor) logger() Logger {
	if e.Logger == nil {
		return &noopLogger{}
	}
	return e.Logger
}

func (e *DockerPGExecutor) dockerBin() string {
	if e.DockerBin == "" {
		return "docker"
	}
	return e.DockerBin
}

// Dump implements PGExecutor.
func (e *DockerPGExecutor) Dump(ctx context.Context, db DBContext, outFile string, format string) error {
	return dumpToFile(ctx, e, e.withAccess(ctx, db), outFile, format)
}

// VerifyDumpFile implements PGExecutor.
func (e *DockerPGExecutor) VerifyDumpFile(ctx context.Context, db DBContext, file string, format string) error {
	if err := e.checkTarget(db); err != nil {
		return err
	}
	return verifyDumpFile(ctx, e, db, file, format)
}

// Restore implements PGExecutor.
func (e *DockerPGExecutor) Restore(ctx context.Context, db DBContext, inFile string, format string) error {
	return restoreFromFile(ctx, e, e.withAccess(ctx, db), inFile, format)
}

// DescribeDatabase implements PGExecutor.
func (e *DockerPGExecutor) DescribeDatabase(ctx context.Context, db DBContext) (DatabaseSummary, error) {
	return describeDatabase(ctx, e, e.withAccess(ctx, db))
}

// CheckTools implements PGExecutor.
func (e *DockerPGExecutor) CheckTools(ctx context.Context, db DBContext) error {
	return checkTools(ctx, e, e.withAccess(ctx, db))
}

// Query implements PGExecutor.
func (e *DockerPGExecutor) Query(ctx context.Context, db DBContext, queries ...string) (string, error) {
	return readOnlyQuery(ctx, e, e.withAccess(ctx, db), queries...)
}

// Ping implements PGExecutor.
func (e *DockerPGExecutor) Ping(ctx context.Context, db DBContext) error {
	return ping(ctx, e, e.withAccess(ctx, db))
}

// WaitReady implements PGExecutor.
func (e *DockerPGExecutor) WaitReady(ctx context.Context, db DBContext, timeout time.Duration) error {
	return waitReady(ctx, e, db, timeout)
}
