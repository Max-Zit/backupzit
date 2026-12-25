package agent

import (
	"context"
	"strings"
	"sync/atomic"

	"github.com/max-zit/backupzit/internal/api"
)

type repoCreatedKey struct{}

// watchRepoCreated lets the run of ctx learn that it created a repository.
func watchRepoCreated(ctx context.Context) (context.Context, *atomic.Bool) {
	b := new(atomic.Bool)
	return context.WithValue(ctx, repoCreatedKey{}, b), b
}

func noteRepoCreated(ctx context.Context) {
	if b, ok := ctx.Value(repoCreatedKey{}).(*atomic.Bool); ok {
		b.Store(true)
	}
}

// noteNewRepo warns that the storage was empty although it held backups.
// The run itself goes on: a backup in the wrong place beats none.
func noteNewRepo(res *api.RunResult) {
	const msg = "The storage held no repository, although the console knows earlier backups there. A new one was created. " +
		"Check that the right disk or share is mounted; the earlier backups cannot be restored from here"
	if res.Status == api.StatusSuccess {
		res.Status = api.StatusWarning
	}
	if m := strings.TrimRight(strings.TrimSpace(res.Message), "."); m != "" {
		res.Message = msg + ". " + m
	} else {
		res.Message = msg
	}
}
