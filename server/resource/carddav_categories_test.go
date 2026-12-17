package resource

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestNormalizeCardDAVCategories(t *testing.T) {
	cases := []struct {
		name, input, want string
	}{
		{
			name:  "escaped comma stays in its item",
			input: "CATEGORIES:Design\\, Research,Partners\r\n",
			want:  "CATEGORIES:Design\\, Research\r\nCATEGORIES:Partners\r\n",
		},
		{
			name:  "comma after an escaped backslash is a separator",
			input: "CATEGORIES:Backslash\\\\,Next\r\n",
			want:  "CATEGORIES:Backslash\\\\\r\nCATEGORIES:Next\r\n",
		},
		{
			name:  "folded grouped property with quoted parameters",
			input: "item1.categories;X-LABEL=\"a:b,c\":Design\\\r\n\t, Research,Partners\r\n",
			want:  "item1.categories;X-LABEL=\"a:b,c\":Design\\, Research\r\nitem1.categories;X-LABEL=\"a:b,c\":Partners\r\n",
		},
		{
			name:  "other properties and already separate categories",
			input: "NOTE:Keep,this\r\n and this\r\nCATEGORIES:Design\\, Research\r\nCATEGORIES:Partners\r\nEND:VCARD",
			want:  "NOTE:Keep,this\r\n and this\r\nCATEGORIES:Design\\, Research\r\nCATEGORIES:Partners\r\nEND:VCARD",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := normalizeCardDAVCategories(iotest.OneByteReader(strings.NewReader(tc.input)))
			got, err := io.ReadAll(reader)
			if err != nil || string(got) != tc.want {
				t.Fatalf("normalized card = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestNormalizeCardDAVCategoriesPreservesReadErrors(t *testing.T) {
	inputErr := errors.New("request body interrupted")
	input := io.MultiReader(strings.NewReader("CATEGORIES:Design,Partners\r\n"), iotest.ErrReader(inputErr))
	got, err := io.ReadAll(normalizeCardDAVCategories(input))
	if !errors.Is(err, inputErr) || string(got) != "CATEGORIES:Design\r\nCATEGORIES:Partners\r\n" {
		t.Fatalf("normalized card = %q, %v; want the split properties and the original read error", got, err)
	}
}
