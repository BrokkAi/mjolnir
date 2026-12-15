package sessionruntime

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	os.Exit(RunWithAWSHelperFixture(m.Run))
}
