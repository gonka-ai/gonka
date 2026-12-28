package artifacts

import (
	"reflect"
	"testing"
)

func TestArtifactStoreInterfaceHasNoFlushedDepth(t *testing.T) {
	iface := reflect.TypeOf((*ArtifactStore)(nil)).Elem()
	if _, ok := iface.MethodByName("FlushedDepth"); ok {
		t.Fatal("ArtifactStore still exposes FlushedDepth; flushed depth is read through GetFlushedSnapshot")
	}
	store := reflect.TypeOf((*SMSTArtifactStore)(nil))
	if _, ok := store.MethodByName("FlushedDepth"); ok {
		t.Fatal("SMSTArtifactStore still exposes FlushedDepth; flushed depth is read through GetFlushedSnapshot")
	}
}
