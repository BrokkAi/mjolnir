package core

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// CreateOwnerOnlyTemp opens a new private sibling for writers that must stream
// or publish without replacing an existing file.
func CreateOwnerOnlyTemp(directory, prefix string) (*os.File, error) {
	if directory == "" {
		directory = os.TempDir()
	}
	return CreateOwnerOnlyFile(filepath.Join(directory, prefix+rand.Text()))
}

// checkPrivateGrants gets canonical SID strings for effective allow entries.
// Even SYSTEM and Administrators are distinct trustees. Denies cannot excuse
// another trustee's grant, irrespective of ordering and group membership.
func checkPrivateGrants(user, owner string, grants []string) error {
	if user == "" || owner != user {
		return errors.New("file is not owned by the current user")
	}
	return checkGrantSIDs(user, grants)
}

func checkGrantSIDs(user string, grants []string) error {
	if len(grants) == 0 {
		return errors.New("no access granted to the owner")
	}
	for _, trustee := range grants {
		if trustee != user {
			return fmt.Errorf("file grants access to another SID (%s)", trustee)
		}
	}
	return nil
}
