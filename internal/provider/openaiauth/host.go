package openaiauth

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/google/uuid"
)

// hostFileName names the file that keeps this installation's identity toward OpenAI. It lives beside credentials.json and not in the database, so deleting or replacing the database does not make uio register itself again as a new agent on the user's ChatGPT account.
const hostFileName = "chatgpt-host.json"

// host is this installation's identity toward OpenAI's sign-in: the host ID it sends with every sign-in, and the client registrations OpenAI issued, with the account each belongs to. None of it is secret, and logout keeps it, because OpenAI asks each installation to keep one host ID and to reuse a registration when the same account signs in again.
type host struct {
	ID string `json:"host_id"`
	// Registrations maps an issued client ID to the account's "sub" and "email".
	Registrations map[string]map[string]string `json:"registrations"`
	// LoggedOutAt records the Unix nanosecond timestamp of the latest logout so a late browser sign-in callback cannot overwrite a concurrent logout.
	LoggedOutAt int64 `json:"logged_out_at,omitempty"`
}

// readHost loads the host file, or an empty identity when there is none yet. The file is checked like the credentials file, because a replaced host ID would sign the user in as another installation.
func (manager Manager) readHost() (host, error) {
	path := filepath.Join(manager.Dir, hostFileName)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return host{Registrations: map[string]map[string]string{}}, nil
	}
	if err != nil {
		return host{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 1<<20 {
		return host{}, errors.New("unsafe ChatGPT host file")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return host{}, err
	}
	var identity host
	if json.Unmarshal(content, &identity) != nil {
		return host{}, errors.New("invalid ChatGPT host file")
	}
	if identity.Registrations == nil {
		identity.Registrations = map[string]map[string]string{}
	}
	return identity, nil
}

// hostID returns the installation's host ID, creating and saving one on first use. OpenAI accepts a UUID URN, which needs no key material to keep.
func (manager Manager) hostID() (string, error) {
	identity, err := manager.readHost()
	if err != nil || identity.ID != "" {
		return identity.ID, err
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return "", err
	}
	identity.ID = "urn:uuid:" + id.String()
	return identity.ID, manager.saveHost(identity)
}

// saveHost replaces the host file atomically with owner-only permissions.
func (manager Manager) saveHost(identity host) error {
	encoded, err := json.Marshal(identity)
	if err != nil {
		return err
	}
	return manager.writePrivate(hostFileName, encoded)
}
