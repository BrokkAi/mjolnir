package core

import "testing"

func TestPrivateGrantsRequireCurrentOwnerAndOnlyThatSID(t *testing.T) {
	const user = "S-1-5-21-1-2-3-1001"
	for _, tc := range []struct {
		name, owner string
		grants      []string
		allowed     bool
	}{
		{"owner", user, []string{user}, true},
		{"multiple owner grants", user, []string{user, user}, true},
		{"wrong owner", "S-1-5-21-1-2-3-1002", []string{user}, false},
		{"no grants", user, nil, false},
		{"everyone", user, []string{"S-1-1-0", user}, false},
		{"authenticated users", user, []string{user, "S-1-5-11"}, false},
		{"builtin users", user, []string{user, "S-1-5-32-545"}, false},
		{"administrators", user, []string{user, "S-1-5-32-544"}, false},
		{"system", user, []string{user, "S-1-5-18"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkPrivateGrants(user, tc.owner, tc.grants); (err == nil) != tc.allowed {
				t.Fatalf("allowed = %t, error = %v", tc.allowed, err)
			}
		})
	}
}
