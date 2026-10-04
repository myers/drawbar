package types

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A step or composite part without a name: is shown as GitHub shows it:
// its uses:, the first line of its run:, its id, then its number, never
// with empty parentheses (#25).
func TestStepDisplayName(t *testing.T) {
	long := strings.Repeat("x", 100)
	tests := []struct {
		desc, name, uses, run, id string
		want                      string
	}{
		{"name wins", " Build ", "actions/checkout@v4", "make", "b", "Build"},
		{"name keeps its expressions raw", "Test ${{ matrix.os }}", "", "", "", "Test ${{ matrix.os }}"},
		{"uses", "", " actions/checkout@v4 ", "", "co", "Run actions/checkout@v4"},
		{"local uses", "", "./.github/actions/hello", "", "", "Run ./.github/actions/hello"},
		{"run", "", "", "make test", "t", "Run make test"},
		{"first non-empty line", "", "", "\n\n   echo one  \necho two\n", "", "Run echo one"},
		{"truncated", "", "", long, "", "Run " + strings.Repeat("x", 80) + "..."},
		{"secret stays a template", "", "", "curl -H \"${{ secrets.TOKEN }}\" x", "", "Run curl -H \"${{ secrets.TOKEN }}\" x"},
		{"id", "", "", "", "prep", "prep"},
		{"blank run falls through", "", "", "  \n \n", "prep", "prep"},
		{"number", "", "", "", "", "Step 3"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, StepDisplayName(tt.name, tt.uses, tt.run, tt.id, 3), tt.desc)
	}
}

func TestStageDisplayName(t *testing.T) {
	assert.Equal(t, "Pre Checkout", StageDisplayName(StagePre, "Checkout"))
	assert.Equal(t, "Checkout", StageDisplayName(StageMain, "Checkout"))
	assert.Equal(t, "Post Run actions/checkout@v4", StageDisplayName(StagePost, "Run actions/checkout@v4"))
}
