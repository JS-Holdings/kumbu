package memory_test

import (
	"testing"

	"github.com/jsholdings/kumbu/internal/store"
	"github.com/jsholdings/kumbu/internal/store/memory"
	"github.com/jsholdings/kumbu/internal/store/storetest"
)

func TestConformance(t *testing.T) {
	storetest.RunConformance(t, func() store.Backend { return memory.New() })
}
