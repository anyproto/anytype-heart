package acl

import "context"

// aclLock serializes the ACL requests of the account, like a mutex, and can also be
// waited for under a context.
type aclLock chan struct{}

func newAclLock() aclLock {
	return make(aclLock, 1)
}

func (l aclLock) Lock() {
	l <- struct{}{}
}

// LockCtx takes the lock, or returns the error of ctx when it ends first.
func (l aclLock) LockCtx(ctx context.Context) error {
	// a context that has ended never takes the lock, also when the lock is free
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l aclLock) Unlock() {
	<-l
}
