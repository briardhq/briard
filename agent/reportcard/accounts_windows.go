package reportcard

import (
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// localAccounts are the people's accounts that have signed in here, by both names Windows gives one:
// the account's, and its folder's under C:\Users, which is cut short for a Microsoft account.
func localAccounts() []string {
	const profiles = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList`
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, profiles, registry.ENUMERATE_SUB_KEYS|registry.WOW64_64KEY)
	if err != nil {
		return nil
	}
	defer k.Close()
	sids, _ := k.ReadSubKeyNames(-1)
	var out []string
	for _, s := range sids {
		if !strings.HasPrefix(s, "S-1-5-21-") && !strings.HasPrefix(s, "S-1-12-1-") {
			continue // the system's own accounts
		}
		if sid, err := windows.StringToSid(s); err == nil {
			if name, _, _, err := sid.LookupAccount(""); err == nil {
				out = append(out, name)
			}
		}
		p, err := registry.OpenKey(registry.LOCAL_MACHINE, profiles+`\`+s, registry.QUERY_VALUE|registry.WOW64_64KEY)
		if err != nil {
			continue
		}
		if dir, _, err := p.GetStringValue("ProfileImagePath"); err == nil {
			out = append(out, dir[strings.LastIndexByte(dir, '\\')+1:])
		}
		p.Close()
	}
	return out
}
