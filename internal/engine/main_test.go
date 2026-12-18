package engine

import (
	"os"
	"testing"

	"github.com/go-extras/goplsd/internal/testgopls"
)

func TestMain(m *testing.M) { os.Exit(testgopls.RunWithCache(m)) }
