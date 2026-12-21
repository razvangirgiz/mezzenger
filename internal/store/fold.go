package store

import (
	"sort"
	"strings"

	"github.com/razvangirgiz/mezzenger/internal/textfold"
)

// Fold lowercases and drops diacritics, so "Zsófia" matches "zsofia" and "ș" matches "s".
func Fold(s string) string {
	out := textfold.StripMarks(s)
	return strings.ToLower(out)
}

func sortChats(chats []Chat) {
	sort.SliceStable(chats, func(i, j int) bool {
		if chats[i].LastActivity != chats[j].LastActivity {
			return chats[i].LastActivity > chats[j].LastActivity
		}
		return chats[i].ID < chats[j].ID
	})
}

func sortContacts(cs []Contact) {
	sort.SliceStable(cs, func(i, j int) bool {
		if (cs[i].ChatID != "") != (cs[j].ChatID != "") {
			return cs[i].ChatID != ""
		}
		return cs[i].Name < cs[j].Name
	})
}
