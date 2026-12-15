package httpx

import "context"

type embeddingDimKey struct{}

// WithEmbeddingDim asks embedding providers for vectors of dim elements for one
// call. It travels in the context because the pkg/ext request is frozen.
func WithEmbeddingDim(ctx context.Context, dim int) context.Context {
	return context.WithValue(ctx, embeddingDimKey{}, dim)
}

// EmbeddingDim returns the requested vector size, or zero for the model default.
func EmbeddingDim(ctx context.Context) int {
	dim, _ := ctx.Value(embeddingDimKey{}).(int)
	return dim
}
