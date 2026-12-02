package application

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/anyproto/any-sync/app"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/core"
)

func TestAccountGlobalP2PRequests(t *testing.T) {
	for _, name := range []string{"create", "select", "restart", "reselect"} {
		t.Run(name, func(t *testing.T) {
			fx := newStartFixture(t)
			fx.Service.rootPath = fx.rootPath
			ctx := context.Background()
			dir := filepath.Join(fx.rootPath, fx.accountId)
			if name != "create" {
				require.NoError(t, core.WalletInitRepo(fx.rootPath, fx.derivedKeys.Identity))
			}
			if name == "reselect" || name == "restart" {
				cfg := config.New()
				cfg.PeferYamuxTransport = true
				cfg.RequestedGlobalP2P = pb.RpcAccount_GlobalP2PEnabled
				fx.app = new(app.App).Register(wallet.NewWithAccountRepo(fx.rootPath, *fx.derivedKeys, "")).Register(cfg)
				require.NoError(t, fx.app.Start(ctx))
				require.NoError(t, fx.acquireAccountLease(ctx, fx.rootPath, fx.accountId))
				before := fx.app
				err := fx.AccountChangeNetworkConfigAndRestart(ctx, &pb.RpcAccountChangeNetworkConfigAndRestartRequest{NetworkMode: pb.RpcAccount_CustomConfig, NetworkCustomConfigFilePath: filepath.Join(dir, "missing.yml")})
				require.ErrorIs(t, err, config.ErrNetworkFileNotFound)
				require.Same(t, before, fx.app)
			}
			stopped := make(chan error, 1)
			end := errors.New("stop after config initialized")
			go func() {
				switch name {
				case "create":
					_, err := fx.AccountCreate(ctx, &pb.RpcAccountCreateRequest{GlobalP2P: pb.RpcAccount_GlobalP2PDisabled})
					stopped <- err
				case "select", "reselect":
					req := fx.selectRequest()
					req.GlobalP2P = pb.RpcAccount_GlobalP2PDisabled
					_, err := fx.AccountSelect(ctx, req)
					stopped <- err
				case "restart":
					stopped <- fx.AccountChangeNetworkConfigAndRestart(ctx, &pb.RpcAccountChangeNetworkConfigAndRestartRequest{GlobalP2P: pb.RpcAccount_GlobalP2PDisabled})
				}
			}()
			select {
			case err := <-stopped:
				t.Fatalf("startup stopped before config initialization: %v", err)
			case <-fx.entered:
			}
			fx.release <- end
			require.ErrorIs(t, <-stopped, end)
			b, err := os.ReadFile(filepath.Join(dir, config.ConfigFileName))
			require.NoError(t, err)
			var saved config.PersistedConfig
			require.NoError(t, json.Unmarshal(b, &saved))
			require.Equal(t, pb.RpcAccount_GlobalP2PDisabled, saved.GlobalP2P)
		})
	}
}
