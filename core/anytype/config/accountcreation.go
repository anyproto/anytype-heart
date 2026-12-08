package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// accountCreationFile marks an AccountCreate that has not finished creating
// the account's Tech Space and account Object on this device. It lives in the
// account's repository, so it exists on the creating device only.
//
// The account Object is never created for an account that exists: a second
// account Object written on top of a derived root would be a parallel branch
// that can win over the real one. The one device that may create it after a
// restart is the one whose AccountCreate was interrupted, and this file is how
// it knows.
//
// The marker authorizes a creation, so it is not taken at its presence: it
// must be a regular file in the expected format that names this account.
// Anything else at its path authorizes nothing.
const accountCreationFile = "account.creating"

const accountCreationVersion = 1

type accountCreationMarker struct {
	Version   int    `json:"version"`
	AccountId string `json:"accountId"`
}

// WriteAccountCreationMarker writes the marker into the directory that is
// about to become the repository of a new account. AccountCreate calls it
// before the repository exists under its name, so there is no moment at which
// the repository of a new account could be taken for an existing one.
func WriteAccountCreationMarker(repoDir, accountId string) error {
	data, err := json.Marshal(accountCreationMarker{Version: accountCreationVersion, AccountId: accountId})
	if err != nil {
		return fmt.Errorf("encode account creation marker: %w", err)
	}
	if err = writeMarkerFile(filepath.Join(repoDir, accountCreationFile), data); err != nil {
		return fmt.Errorf("write account creation marker: %w", err)
	}
	return nil
}

// AccountCreationInProgress reports whether an AccountCreate of this account
// was started on this device and has not finished creating the account Object.
func (c *Config) AccountCreationInProgress(accountId string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.accountCreationPath == "" {
		return c.accountCreating
	}
	data, err := readMarkerFile(c.accountCreationPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Warnf("account creation marker ignored: %v", err)
		}
		return false
	}
	var marker accountCreationMarker
	if err = json.Unmarshal(data, &marker); err != nil {
		log.Warnf("account creation marker ignored: %v", err)
		return false
	}
	if marker.Version != accountCreationVersion || marker.AccountId == "" || marker.AccountId != accountId {
		log.Warnf("account creation marker ignored: it is not for this account")
		return false
	}
	return true
}

// SetAccountCreationInProgress writes or removes the marker.
func (c *Config) SetAccountCreationInProgress(accountId string, inProgress bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accountCreating = inProgress
	if c.accountCreationPath == "" {
		return nil
	}
	if !inProgress {
		if err := removeMarkerFile(c.accountCreationPath); err != nil {
			return fmt.Errorf("remove account creation marker: %w", err)
		}
		return nil
	}
	return WriteAccountCreationMarker(filepath.Dir(c.accountCreationPath), accountId)
}

// initAccountCreation locates the marker in the account's repository.
func (c *Config) initAccountCreation(repoPath string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.DisableFileConfig {
		c.accountCreationPath = filepath.Join(repoPath, accountCreationFile)
	}
}
