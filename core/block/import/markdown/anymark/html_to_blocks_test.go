package anymark

import (
	"encoding/json"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

type TestCase struct {
	Blocks []map[string]interface{} `json:"blocks"`
	HTML   string                   `json:"html"`
	Desc   string                   `json:"desc"`
}

func replaceFakeIds(anySlot []*model.Block) (anySlotConverted []*model.Block) {
	var oldToNew map[string]string
	oldToNew = make(map[string]string)

	for i, _ := range anySlot {
		var oldId = make([]byte, len(anySlot[i].Id))

		newId := fmt.Sprintf("%d", i+1)

		copy(oldId, anySlot[i].Id)
		oldToNew[string(oldId)] = newId
		anySlot[i].Id = newId
	}

	for i, _ := range anySlot {
		cIds := []string{}
		for _, cId := range anySlot[i].ChildrenIds {
			if len(oldToNew[cId]) > 0 {
				cIds = append(cIds, oldToNew[cId])
			}
		}
		anySlot[i].ChildrenIds = cIds
	}

	return anySlot
}

func TestConvertHTMLToBlocks(t *testing.T) {
	bs, err := ioutil.ReadFile("testdata/html_cases.json")
	if err != nil {
		panic(err)
	}
	var testCases []TestCase
	if err := json.Unmarshal(bs, &testCases); err != nil {
		panic(err)
	}

	var dumpTests = os.Getenv("DUMP_TESTS") == "1"
	var dumpPath string
	if dumpTests {
		dumpPath = filepath.Join("testdata", "html")
		os.MkdirAll(dumpPath, 0700)
	}

	for _, testCase := range testCases {
		t.Run(testCase.Desc, func(t *testing.T) {
			blocks, _, err := HTMLToBlocks([]byte(testCase.HTML), "http://test.com/test")
			require.NoError(t, err)

			blocks = replaceFakeIds(blocks)

			actualJson, err := json.Marshal(blocks)
			require.NoError(t, err)

			var actual []map[string]interface{}
			err = json.Unmarshal(actualJson, &actual)
			if dumpTests {
				ioutil.WriteFile(filepath.Join(dumpPath, filepath.Clean(testCase.Desc)+".html"), []byte(testCase.HTML), 0644)
			}
			require.NoError(t, err)

			if !reflect.DeepEqual(testCase.Blocks, actual) {
				fmt.Println("real output:\n", string(actualJson))
				fmt.Println("expected:\n", testCase.Blocks)
				require.Equal(t, testCase.Blocks, actual)
			}
		})
	}
}

func TestHTMLToBlocksKeepsZeroWidthNonJoiner(t *testing.T) {
	const word = "می\u200cروم"
	for _, tc := range []struct {
		name      string
		html      string
		wantText  string
		wantMarks []*model.BlockContentTextMark
	}{
		{
			name:     "word in a paragraph",
			html:     "<p>" + word + "</p>",
			wantText: word,
		},
		{
			name:     "bold word in a sentence",
			html:     "<p>من <strong>" + word + "</strong></p>",
			wantText: "من " + word,
			wantMarks: []*model.BlockContentTextMark{
				{Range: &model.Range{From: 3, To: 9}, Type: model.BlockContentTextMark_Bold},
			},
		},
		{
			name:     "Devanagari conjunct in a heading",
			html:     "<h2>क्\u200cष</h2>",
			wantText: "क्\u200cष",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// when
			blocks, _, err := HTMLToBlocks([]byte(tc.html), "")

			// then
			require.NoError(t, err)
			require.Len(t, blocks, 1)
			got := blocks[0].GetText()
			require.NotNil(t, got)
			require.Equal(t, tc.wantText, got.Text)
			require.Equal(t, tc.wantMarks, got.GetMarks().GetMarks())
		})
	}
}
