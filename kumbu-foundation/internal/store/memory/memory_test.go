package memory_test

import (
	"testing"

	"github.com/js-holdings/kumbu/internal/store"
	"github.com/js-holdings/kumbu/internal/store/memory"
	"github.com/js-holdings/kumbu/internal/store/storetest"
)

func TestConformance(t *testing.T) {
	storetest.RunConformance(t, func() store.Backend { return memory.New() })
}
