package config

import (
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
const accountCreationFile = "account.creating"

// AccountCreationInProgress reports whether an AccountCreate on this device
// was started and has not finished creating the account Object.
func (c *Config) AccountCreationInProgress() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.accountCreationPath == "" {
		return c.accountCreating
	}
	_, err := os.Stat(c.accountCreationPath)
	return err == nil
}

// SetAccountCreationInProgress writes or removes the marker.
func (c *Config) SetAccountCreationInProgress(inProgress bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accountCreating = inProgress
	if c.accountCreationPath == "" {
		return nil
	}
	if !inProgress {
		if err := os.Remove(c.accountCreationPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove account creation marker: %w", err)
		}
		return nil
	}
	f, err := os.OpenFile(c.accountCreationPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("create account creation marker: %w", err)
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync account creation marker: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("close account creation marker: %w", err)
	}
	return nil
}

// initAccountCreation locates the marker in the account's repository.
func (c *Config) initAccountCreation(repoPath string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.DisableFileConfig {
		c.accountCreationPath = filepath.Join(repoPath, accountCreationFile)
	}
}
