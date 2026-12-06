package brainclient

import (
	"context"
	"errors"
	"math"
	"strings"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type EmbeddingConfig struct {
	Kind  string // local or hosted
	Model string // including provider prefix for hosted models
	Dim   int
}

type embedder struct {
	config EmbeddingConfig
	local  *UnixClient
	hosted ext.Gateway
}

// NewEmbedder selects one backend and preserves its model identity in storage.
func NewEmbedder(cfg EmbeddingConfig, local *UnixClient, hosted ext.Gateway) (ext.Embedder, error) {
	if strings.TrimSpace(cfg.Model) == "" || cfg.Dim <= 0 {
		return nil, errors.New("brain: embedder requires model and dimension")
	}
	switch cfg.Kind {
	case "local":
		if local == nil {
			return nil, errors.New("brain: local embedder requires a Unix client")
		}
	case "hosted":
		if hosted == nil {
			return nil, errors.New("brain: hosted embedder requires a gateway")
		}
	default:
		return nil, errors.New("brain: unknown embedding backend")
	}
	return &embedder{cfg, local, hosted}, nil
}

func (e *embedder) Model() string { return e.config.Model }
func (e *embedder) Dim() int      { return e.config.Dim }

func (e *embedder) Embed(ctx context.Context, id core.Identity, query bool, texts []string) ([][]float32, error) {
	if !id.Valid() {
		return nil, core.ErrInvalidIdentity
	}
	var result EmbedResponse
	if e.config.Kind == "local" {
		r, err := e.local.Embed(ctx, EmbedRequest{Call: Call{Identity: id}, Model: e.Model(), Query: query, Texts: texts})
		if err != nil {
			return nil, err
		}
		result = r
	} else {
		r, err := e.hosted.Embed(ctx, ext.EmbedRequest{Identity: id, Model: e.Model(), Query: query, Texts: texts})
		if err != nil {
			return nil, err
		}
		result = EmbedResponse{Model: r.Model, Dim: r.Dim, Vectors: r.Vectors}
	}
	if result.Model != e.Model() || result.Dim != e.Dim() || len(result.Vectors) != len(texts) {
		return nil, errors.New("brain: unexpected embedding model or dimensions")
	}
	for _, v := range result.Vectors {
		var norm float64
		for _, f := range v {
			x := float64(f)
			norm += x * x
		}
		if len(v) != e.Dim() || norm <= 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
			return nil, errors.New("brain: invalid embedding vector")
		}
	}
	return result.Vectors, nil
}
