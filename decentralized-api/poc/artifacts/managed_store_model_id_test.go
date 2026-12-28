package artifacts

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGetStoreForServing_RejectsDotModelIDs(t *testing.T) {
	baseDir := t.TempDir()
	store := NewManagedArtifactStore(baseDir, 3)
	defer store.Close()

	store.ActivateStage(100)
	_, err := store.GetOrCreateStore(100, "model-a")
	assert.NoError(t, err)
	before, err := os.ReadDir(baseDir)
	assert.NoError(t, err)

	for _, modelID := range []string{".", ".."} {
		for _, height := range []int64{100, 101, 102} {
			_, err := store.GetStoreForServing(height, modelID)
			assert.Error(t, err)
		}
	}

	after, err := os.ReadDir(baseDir)
	assert.NoError(t, err)
	assert.Equal(t, len(before), len(after))
}
