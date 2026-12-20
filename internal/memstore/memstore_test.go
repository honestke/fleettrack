package memstore_test

import (
	"testing"

	"github.com/honestke/fleettrack/internal/memstore"
	"github.com/honestke/fleettrack/internal/storetest"
)

func TestConformance(t *testing.T) { storetest.Run(t, memstore.New()) }
