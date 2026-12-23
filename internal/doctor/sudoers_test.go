package doctor

import (
	"testing"

	"github.com/lknappich/syncctl/internal/sudoerstest"
)

func TestDocumentedSudoersRulesCoverTheDBKeyCheck(t *testing.T) {
	sudoerstest.Check(t, nil, dbKeyPresentCmd)
}
