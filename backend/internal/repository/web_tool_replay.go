package repository

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

const webToolBatchPrefix = "web_tool_batch:"

// Pipelines also work with cluster slots. Set once so a late retry does
// not overwrite a different batch sharing a client-supplied identifier.
func (c *gatewayCache) SaveWebToolBatch(ctx context.Context, keys []string, data []byte) error {
	_, err := c.rdb.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for _, key := range keys {
			pipe.SetNX(ctx, webToolBatchPrefix+key, data, 30*time.Minute)
		}
		return nil
	})
	return err
}

func (c *gatewayCache) LoadWebToolBatch(ctx context.Context, keys []string) ([]byte, error) {
	commands, err := c.rdb.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for _, key := range keys {
			pipe.Get(ctx, webToolBatchPrefix+key)
		}
		return nil
	})
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	for _, cmd := range commands {
		value, err := cmd.(*redis.StringCmd).Bytes()
		if errors.Is(err, redis.Nil) {
			continue
		}
		return value, err
	}
	return nil, nil
}
