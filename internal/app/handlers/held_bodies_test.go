package handlers

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestHeldBodies(t *testing.T) {
	t.Parallel()
	app := &Application{}
	body := func(size int64) *heldBody { return app.holdBody(&proxyRequest{contentLength: size}) }

	first := body(maxHeldBodies - 10)
	assert.True(t, first.mayWait())
	assert.True(t, first.mayWait(), "it is counted once")
	small, large, unknown := body(10), body(11), body(-1)
	assert.False(t, large.mayWait())
	assert.False(t, unknown.mayWait())
	assert.True(t, small.mayWait())
	for _, held := range []*heldBody{first, small, large, unknown} {
		held.release()
	}
	assert.Zero(t, app.heldBodies.Load())

	huge := body(4 * maxHeldBodies)
	assert.True(t, huge.mayWait(), "one that is alone waits whatever its size")
	assert.False(t, body(1).mayWait())
	huge.release()
	assert.Zero(t, app.heldBodies.Load())
}
