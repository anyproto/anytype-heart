package core

import (
	"context"

	"github.com/anyproto/any-sync/net"

	"github.com/anyproto/anytype-heart/core/anytype/config"
	"github.com/anyproto/anytype-heart/core/application"
	"github.com/anyproto/anytype-heart/core/session"
	"github.com/anyproto/anytype-heart/core/syncgrants"
	walletComp "github.com/anyproto/anytype-heart/core/wallet"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/datastore/anystoremigrate"
	"github.com/anyproto/anytype-heart/space/spacecore/storage/migrator"
	"github.com/anyproto/anytype-heart/util/grpcprocess"
	"github.com/anyproto/anytype-heart/util/localorigin"
)

func (mw *Middleware) AccountCreate(cctx context.Context, req *pb.RpcAccountCreateRequest) *pb.RpcAccountCreateResponse {
	newAccount, err := mw.applicationService.AccountCreate(cctx, req)
	code := mapErrorCode(err,
		errToCode(config.ErrNetworkFileFailedToRead, pb.RpcAccountCreateResponseError_CONFIG_FILE_INVALID),
		errToCode(config.ErrNetworkFileNotFound, pb.RpcAccountCreateResponseError_CONFIG_FILE_NOT_FOUND),
		errToCode(config.ErrNetworkIdMismatch, pb.RpcAccountCreateResponseError_CONFIG_FILE_NETWORK_ID_MISMATCH),
		errToCode(application.ErrFailedToStopApplication, pb.RpcAccountCreateResponseError_FAILED_TO_STOP_RUNNING_NODE),
		errToCode(application.ErrFailedToStartApplication, pb.RpcAccountCreateResponseError_ACCOUNT_CREATED_BUT_FAILED_TO_START_NODE),
		errToCode(application.ErrFailedToCreateLocalRepo, pb.RpcAccountCreateResponseError_FAILED_TO_CREATE_LOCAL_REPO),
		errToCode(application.ErrFailedToWriteConfig, pb.RpcAccountCreateResponseError_FAILED_TO_WRITE_CONFIG),
		errToCode(application.ErrSetDetails, pb.RpcAccountCreateResponseError_ACCOUNT_CREATED_BUT_FAILED_TO_SET_NAME),
		errToCode(context.Canceled, pb.RpcAccountCreateResponseError_ACCOUNT_CREATION_IS_CANCELED),
		errToCode(application.ErrAnotherProcessIsRunning, pb.RpcAccountCreateResponseError_ANOTHER_ANYTYPE_PROCESS_IS_RUNNING),
	)
	return &pb.RpcAccountCreateResponse{
		Config:  nil,
		Account: newAccount,
		Error: &pb.RpcAccountCreateResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountRecover(cctx context.Context, _ *pb.RpcAccountRecoverRequest) *pb.RpcAccountRecoverResponse {
	err := mw.applicationService.AccountRecover()
	code := mapErrorCode(err,
		errToCode(application.ErrNoMnemonicProvided, pb.RpcAccountRecoverResponseError_NEED_TO_RECOVER_WALLET_FIRST),
		errToCode(application.ErrBadInput, pb.RpcAccountRecoverResponseError_BAD_INPUT),
	)
	return &pb.RpcAccountRecoverResponse{
		Error: &pb.RpcAccountRecoverResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountMigrate(cctx context.Context, req *pb.RpcAccountMigrateRequest) *pb.RpcAccountMigrateResponse {
	freeSpaceErr := &migrator.NotEnoughFreeSpaceError{}

	err := mw.applicationService.AccountMigrate(cctx, req)
	code := mapErrorCode(err,
		errToCode(application.ErrBadInput, pb.RpcAccountMigrateResponseError_BAD_INPUT),
		errToCode(application.ErrAccountNotFound, pb.RpcAccountMigrateResponseError_ACCOUNT_NOT_FOUND),
		errToCode(context.Canceled, pb.RpcAccountMigrateResponseError_CANCELED),
		errTypeToCode(&freeSpaceErr, pb.RpcAccountMigrateResponseError_NOT_ENOUGH_FREE_SPACE),
		errToCode(application.ErrAnotherProcessIsRunning, pb.RpcAccountMigrateResponseError_ANOTHER_ANYTYPE_PROCESS_IS_RUNNING),
	)

	return &pb.RpcAccountMigrateResponse{
		Error: &pb.RpcAccountMigrateResponseError{
			Code:          code,
			Description:   getErrorDescription(err),
			RequiredSpace: int64(freeSpaceErr.Required),
		},
	}
}

func (mw *Middleware) AccountMigrateCancel(cctx context.Context, req *pb.RpcAccountMigrateCancelRequest) *pb.RpcAccountMigrateCancelResponse {
	err := mw.applicationService.AccountMigrateCancel(cctx, req)
	code := mapErrorCode(err,
		errToCode(application.ErrBadInput, pb.RpcAccountMigrateCancelResponseError_BAD_INPUT),
	)
	return &pb.RpcAccountMigrateCancelResponse{
		Error: &pb.RpcAccountMigrateCancelResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountSelect(cctx context.Context, req *pb.RpcAccountSelectRequest) *pb.RpcAccountSelectResponse {
	account, err := mw.applicationService.AccountSelect(cctx, req)
	return &pb.RpcAccountSelectResponse{
		Config:  nil,
		Account: account,
		Error:   accountSelectError(err),
	}
}

func accountSelectError(err error) *pb.RpcAccountSelectResponseError {
	migrationSpaceErr := &anystoremigrate.NotEnoughSpaceError{}
	code := mapErrorCode(err,
		errTypeToCode(&migrationSpaceErr, pb.RpcAccountSelectResponseError_NOT_ENOUGH_FREE_SPACE),
		errToCode(config.ErrNetworkFileFailedToRead, pb.RpcAccountSelectResponseError_CONFIG_FILE_INVALID),
		errToCode(config.ErrNetworkFileNotFound, pb.RpcAccountSelectResponseError_CONFIG_FILE_NOT_FOUND),
		errToCode(config.ErrNetworkIdMismatch, pb.RpcAccountSelectResponseError_CONFIG_FILE_NETWORK_ID_MISMATCH),
		errToCode(application.ErrEmptyAccountID, pb.RpcAccountSelectResponseError_BAD_INPUT),
		errToCode(application.ErrBadInput, pb.RpcAccountSelectResponseError_BAD_INPUT),
		errToCode(application.ErrFailedToStopApplication, pb.RpcAccountSelectResponseError_FAILED_TO_STOP_SEARCHER_NODE),
		errToCode(application.ErrNoMnemonicProvided, pb.RpcAccountSelectResponseError_LOCAL_REPO_NOT_EXISTS_AND_MNEMONIC_NOT_SET),
		errToCode(application.ErrFailedToCreateLocalRepo, pb.RpcAccountSelectResponseError_FAILED_TO_CREATE_LOCAL_REPO),
		errToCode(application.ErrFailedToFindAccountInfo, pb.RpcAccountSelectResponseError_FAILED_TO_FIND_ACCOUNT_INFO),
		errToCode(context.Canceled, pb.RpcAccountSelectResponseError_ACCOUNT_LOAD_IS_CANCELED),
		errToCode(application.ErrAnotherProcessIsRunning, pb.RpcAccountSelectResponseError_ANOTHER_ANYTYPE_PROCESS_IS_RUNNING),
		errToCode(application.ErrIncompatibleVersion, pb.RpcAccountSelectResponseError_FAILED_TO_FETCH_REMOTE_NODE_HAS_INCOMPATIBLE_PROTO_VERSION),
		errToCode(application.ErrFailedToStartApplication, pb.RpcAccountSelectResponseError_FAILED_TO_RUN_NODE),
		errToCode(application.ErrAccountStoreIsNotMigrated, pb.RpcAccountSelectResponseError_ACCOUNT_STORE_NOT_MIGRATED),
	)
	return &pb.RpcAccountSelectResponseError{
		Code:          code,
		Description:   getErrorDescription(err),
		RequiredSpace: int64(migrationSpaceErr.Needed),
	}
}

func (mw *Middleware) AccountStop(_ context.Context, req *pb.RpcAccountStopRequest) *pb.RpcAccountStopResponse {
	err := mw.applicationService.AccountStop(req)
	code := mapErrorCode(err,
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountStopResponseError_ACCOUNT_IS_NOT_RUNNING),
		errToCode(application.ErrFailedToRemoveAccountData, pb.RpcAccountStopResponseError_FAILED_TO_REMOVE_ACCOUNT_DATA),
		errToCode(application.ErrFailedToStopApplication, pb.RpcAccountStopResponseError_FAILED_TO_STOP_NODE),
	)
	return &pb.RpcAccountStopResponse{
		Error: &pb.RpcAccountStopResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountPreloadRemainingSpaces(cctx context.Context, _ *pb.RpcAccountPreloadRemainingSpacesRequest) *pb.RpcAccountPreloadRemainingSpacesResponse {
	err := mw.applicationService.AccountPreloadRemainingSpaces(cctx)
	code := mapErrorCode(err,
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountPreloadRemainingSpacesResponseError_ACCOUNT_IS_NOT_RUNNING),
	)
	return &pb.RpcAccountPreloadRemainingSpacesResponse{
		Error: &pb.RpcAccountPreloadRemainingSpacesResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountChangeNetworkConfigAndRestart(ctx context.Context, req *pb.RpcAccountChangeNetworkConfigAndRestartRequest) *pb.RpcAccountChangeNetworkConfigAndRestartResponse {
	err := mw.applicationService.AccountChangeNetworkConfigAndRestart(ctx, req)
	code := mapErrorCode(err,
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountChangeNetworkConfigAndRestartResponseError_ACCOUNT_IS_NOT_RUNNING),
		errToCode(application.ErrFailedToStopApplication, pb.RpcAccountChangeNetworkConfigAndRestartResponseError_ACCOUNT_FAILED_TO_STOP),
		errToCode(config.ErrNetworkFileFailedToRead, pb.RpcAccountChangeNetworkConfigAndRestartResponseError_CONFIG_FILE_INVALID),
		errToCode(config.ErrNetworkFileNotFound, pb.RpcAccountChangeNetworkConfigAndRestartResponseError_CONFIG_FILE_NOT_FOUND),
		errToCode(config.ErrNetworkIdMismatch, pb.RpcAccountChangeNetworkConfigAndRestartResponseError_CONFIG_FILE_NETWORK_ID_MISMATCH),
	)
	return &pb.RpcAccountChangeNetworkConfigAndRestartResponse{
		Error: &pb.RpcAccountChangeNetworkConfigAndRestartResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountMove(cctx context.Context, req *pb.RpcAccountMoveRequest) *pb.RpcAccountMoveResponse {
	err := mw.applicationService.AccountMove(req)
	code := mapErrorCode(err,
		errToCode(application.ErrFailedToGetConfig, pb.RpcAccountMoveResponseError_FAILED_TO_GET_CONFIG),
		errToCode(application.ErrFailedToIdentifyAccountDir, pb.RpcAccountMoveResponseError_FAILED_TO_IDENTIFY_ACCOUNT_DIR),
		errToCode(application.ErrFailedToCreateLocalRepo, pb.RpcAccountMoveResponseError_FAILED_TO_CREATE_LOCAL_REPO),
		errToCode(application.ErrFailedToRemoveAccountData, pb.RpcAccountMoveResponseError_FAILED_TO_REMOVE_ACCOUNT_DATA),
		errToCode(application.ErrFailedToStopApplication, pb.RpcAccountMoveResponseError_FAILED_TO_STOP_NODE),
		errToCode(application.ErrFailedToWriteConfig, pb.RpcAccountMoveResponseError_FAILED_TO_WRITE_CONFIG),
	)
	return &pb.RpcAccountMoveResponse{
		Error: &pb.RpcAccountMoveResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountDelete(cctx context.Context, _ *pb.RpcAccountDeleteRequest) *pb.RpcAccountDeleteResponse {
	status, err := mw.applicationService.AccountDelete(cctx)
	code := mapErrorCode(err,
		errToCode(application.ErrAccountIsAlreadyDeleted, pb.RpcAccountDeleteResponseError_ACCOUNT_IS_ALREADY_DELETED),
		errToCode(net.ErrUnableToConnect, pb.RpcAccountDeleteResponseError_UNABLE_TO_CONNECT),
	)
	return &pb.RpcAccountDeleteResponse{
		Status: status,
		Error: &pb.RpcAccountDeleteResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountRevertDeletion(cctx context.Context, req *pb.RpcAccountRevertDeletionRequest) *pb.RpcAccountRevertDeletionResponse {
	status, err := mw.applicationService.AccountRevertDeletion(cctx)
	code := mapErrorCode(err,
		errToCode(application.ErrAccountIsActive, pb.RpcAccountRevertDeletionResponseError_ACCOUNT_IS_ACTIVE),
		errToCode(net.ErrUnableToConnect, pb.RpcAccountRevertDeletionResponseError_UNABLE_TO_CONNECT),
	)
	return &pb.RpcAccountRevertDeletionResponse{
		Status: status,
		Error: &pb.RpcAccountRevertDeletionResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountConfigUpdate(_ context.Context, req *pb.RpcAccountConfigUpdateRequest) *pb.RpcAccountConfigUpdateResponse {
	err := mw.applicationService.AccountConfigUpdate(req)
	code := mapErrorCode(err,
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountConfigUpdateResponseError_ACCOUNT_IS_NOT_RUNNING),
		errToCode(application.ErrFailedToWriteConfig, pb.RpcAccountConfigUpdateResponseError_FAILED_TO_WRITE_CONFIG),
	)
	return &pb.RpcAccountConfigUpdateResponse{
		Error: &pb.RpcAccountConfigUpdateResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountRecoverFromLegacyExport(cctx context.Context, req *pb.RpcAccountRecoverFromLegacyExportRequest) *pb.RpcAccountRecoverFromLegacyExportResponse {
	resp, err := mw.applicationService.RecoverFromLegacy(req)
	code := mapErrorCode(err,
		errToCode(application.ErrAccountMismatch, pb.RpcAccountRecoverFromLegacyExportResponseError_DIFFERENT_ACCOUNT),
		errToCode(application.ErrBadInput, pb.RpcAccountRecoverFromLegacyExportResponseError_BAD_INPUT),
		errToCode(application.ErrAnotherProcessIsRunning, pb.RpcAccountRecoverFromLegacyExportResponseError_ANOTHER_ANYTYPE_PROCESS_IS_RUNNING),
	)
	return &pb.RpcAccountRecoverFromLegacyExportResponse{
		AccountId:       resp.AccountId,
		PersonalSpaceId: resp.PersonalSpaceId,
		Error: &pb.RpcAccountRecoverFromLegacyExportResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountEnableLocalNetworkSync(_ context.Context, req *pb.RpcAccountEnableLocalNetworkSyncRequest) *pb.RpcAccountEnableLocalNetworkSyncResponse {
	err := mw.applicationService.EnableLocalNetworkSync()
	code := mapErrorCode(err,
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountEnableLocalNetworkSyncResponseError_ACCOUNT_IS_NOT_RUNNING),
	)
	return &pb.RpcAccountEnableLocalNetworkSyncResponse{
		Error: &pb.RpcAccountEnableLocalNetworkSyncResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountGlobalP2PSet(_ context.Context, req *pb.RpcAccountGlobalP2PSetRequest) *pb.RpcAccountGlobalP2PSetResponse {
	err := mw.applicationService.SetGlobalP2P(req.Enabled)
	code := mapErrorCode(err,
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountGlobalP2PSetResponseError_ACCOUNT_IS_NOT_RUNNING),
	)
	return &pb.RpcAccountGlobalP2PSetResponse{
		Error: &pb.RpcAccountGlobalP2PSetResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

// AccountSyncGrantsGet returns whether the network takes the account's writes now: what
// the last accountSyncGrantsUpdate event said.
func (mw *Middleware) AccountSyncGrantsGet(_ context.Context, _ *pb.RpcAccountSyncGrantsGetRequest) *pb.RpcAccountSyncGrantsGetResponse {
	a := mw.applicationService.GetApp()
	if a == nil {
		return &pb.RpcAccountSyncGrantsGetResponse{
			Error: &pb.RpcAccountSyncGrantsGetResponseError{
				Code:        pb.RpcAccountSyncGrantsGetResponseError_ACCOUNT_IS_NOT_RUNNING,
				Description: getErrorDescription(application.ErrApplicationIsNotRunning),
			},
		}
	}
	account := syncgrants.FromApp(a).Account()
	return &pb.RpcAccountSyncGrantsGetResponse{
		Error:     &pb.RpcAccountSyncGrantsGetResponseError{Code: pb.RpcAccountSyncGrantsGetResponseError_NULL},
		SyncWrite: account.SyncWrite,
		FileWrite: account.FileWrite,
	}
}

func (mw *Middleware) AccountChangeJsonApiAddr(ctx context.Context, req *pb.RpcAccountChangeJsonApiAddrRequest) *pb.RpcAccountChangeJsonApiAddrResponse {
	status, err := mw.applicationService.AccountChangeJsonApiAddr(ctx, req.ListenAddr)
	code := mapErrorCode(err,
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountChangeJsonApiAddrResponseError_ACCOUNT_IS_NOT_RUNNING),
	)
	return &pb.RpcAccountChangeJsonApiAddrResponse{
		Status: status,
		Error: &pb.RpcAccountChangeJsonApiAddrResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

// accountLocalLinkNewChallengeErrorCode is AccountLocalLinkNewChallenge's
// error mapping, extracted so the mapping itself is pinned by test: the
// challenge flow's §11.7 issuance guards (empty / over-long app name) join
// with application.ErrBadInput, and without the ErrBadInput row — which its
// sibling CreateApp always had — a pairing client saw code 1 UNKNOWN_ERROR
// ("something went wrong") instead of BAD_INPUT ("app name is required")
// for a permanent input mistake (review H2).
func accountLocalLinkNewChallengeErrorCode(err error) pb.RpcAccountLocalLinkNewChallengeResponseErrorCode {
	return mapErrorCode(err,
		errToCode(session.ErrTooManyChallengeRequests, pb.RpcAccountLocalLinkNewChallengeResponseError_TOO_MANY_REQUESTS),
		errToCode(session.ErrTooManyCallerChallengeRequests, pb.RpcAccountLocalLinkNewChallengeResponseError_TOO_MANY_REQUESTS),
		// This caller already has a prompt on screen, or the user denied it
		// during this app run. Both are refusals to raise a second prompt,
		// which is what TOO_MANY_REQUESTS means here; without these rows the
		// two most common post-launch outcomes answered UNKNOWN_ERROR and a
		// client could only retry, burning budget and re-prompting.
		errToCode(session.ErrChallengePendingApproval, pb.RpcAccountLocalLinkNewChallengeResponseError_TOO_MANY_REQUESTS),
		errToCode(session.ErrChallengeDenied, pb.RpcAccountLocalLinkNewChallengeResponseError_TOO_MANY_REQUESTS),
		errToCode(session.ErrChallengeAttemptsExceeded, pb.RpcAccountLocalLinkNewChallengeResponseError_TOO_MANY_REQUESTS),
		// same rejected-scope error, same code as CreateApp — the two guards
		// are a deliberate pair
		errToCode(session.ErrInvalidScope, pb.RpcAccountLocalLinkNewChallengeResponseError_BAD_INPUT),
		errToCode(walletComp.ErrInvalidGrant, pb.RpcAccountLocalLinkNewChallengeResponseError_BAD_INPUT),
		errToCode(application.ErrBadInput, pb.RpcAccountLocalLinkNewChallengeResponseError_BAD_INPUT),
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountLocalLinkNewChallengeResponseError_ACCOUNT_IS_NOT_RUNNING),
	)
}

func (mw *Middleware) AccountLocalLinkNewChallenge(ctx context.Context, request *pb.RpcAccountLocalLinkNewChallengeRequest) *pb.RpcAccountLocalLinkNewChallengeResponse {
	info := getClientInfo(ctx)
	info.Name = request.AppName
	challengeId, err := mw.applicationService.LinkLocalStartNewChallenge(request.Scope, &info, request.RequestedPerm)
	code := accountLocalLinkNewChallengeErrorCode(err)

	return &pb.RpcAccountLocalLinkNewChallengeResponse{
		ChallengeId: challengeId,
		Error: &pb.RpcAccountLocalLinkNewChallengeResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

// AccountLocalLinkApproveChallenge carries the user's answer to a pairing
// prompt. It is the only place a challenge code is minted, and the code is
// returned here rather than broadcast, so it reaches only the session that
// approved.
//
// This method must stay out of both noAuthMethods and limitedScopeMethods in
// core/auth.go: falling through both is what restricts it to AccountAuth_Full,
// i.e. the desktop UI. Listing it in noAuthMethods would let any local process
// approve its own pairing.
//
// That scope check is the whole access control, and an Origin check on top of
// it would be theater. Full scope is unreachable through pairing — a challenge
// mints Limited or JsonAPI only (core/session/challenge.go) — so reaching this
// method at all takes the mnemonic or account key, and a caller holding either
// skips the prompt entirely with AccountLocalLinkCreateApp. Approving also has
// nothing to brute-force: it mints the code rather than checking one, and the
// guessing surface is SolveChallenge, which has its own per-challenge and
// per-run budgets. Refusing browser callers here only locks out a desktop
// client served over http, which every non-packaged build is.
func (mw *Middleware) AccountLocalLinkApproveChallenge(_ context.Context, req *pb.RpcAccountLocalLinkApproveChallengeRequest) *pb.RpcAccountLocalLinkApproveChallengeResponse {
	challenge, _, err := mw.applicationService.LinkLocalApproveChallenge(req.ProcessPath, req.Origin, req.Allow, req.Grant)
	if err == nil {
		return &pb.RpcAccountLocalLinkApproveChallengeResponse{
			Challenge: challenge,
			Error: &pb.RpcAccountLocalLinkApproveChallengeResponseError{
				Code: pb.RpcAccountLocalLinkApproveChallengeResponseError_NULL,
			},
		}
	}
	code := accountLocalLinkApproveChallengeErrorCode(err)
	return &pb.RpcAccountLocalLinkApproveChallengeResponse{
		Error: &pb.RpcAccountLocalLinkApproveChallengeResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

// accountLocalLinkApproveChallengeErrorCode maps the approval flow's errors,
// its sibling of accountLocalLinkNewChallengeErrorCode. The grant rows are
// load-bearing: every grant refusal from the approve path wraps
// wallet.ErrInvalidGrant (a missing grant on a JsonAPI approval included), so
// a desktop sending a malformed picker result gets BAD_INPUT — a permanent
// input mistake — rather than code 1 UNKNOWN_ERROR.
func accountLocalLinkApproveChallengeErrorCode(err error) pb.RpcAccountLocalLinkApproveChallengeResponseErrorCode {
	return mapErrorCode(err,
		errToCode(session.ErrNoPendingChallenge, pb.RpcAccountLocalLinkApproveChallengeResponseError_NO_PENDING_CHALLENGE),
		errToCode(walletComp.ErrInvalidGrant, pb.RpcAccountLocalLinkApproveChallengeResponseError_BAD_INPUT),
		errToCode(application.ErrBadInput, pb.RpcAccountLocalLinkApproveChallengeResponseError_BAD_INPUT),
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountLocalLinkApproveChallengeResponseError_ACCOUNT_IS_NOT_RUNNING),
	)
}

// accountLocalLinkSolveChallengeErrorCode is AccountLocalLinkSolveChallenge's
// error mapping, extracted so the mapping itself is pinned by test — the
// sibling of accountLocalLinkNewChallengeErrorCode, and extracted for the same
// reason: a code that exists in the proto but has no row here is unreachable,
// which is how CHALLENGE_NOT_APPROVED shipped documented and dead.
func accountLocalLinkSolveChallengeErrorCode(err error) pb.RpcAccountLocalLinkSolveChallengeResponseErrorCode {
	return mapErrorCode(err,
		errToCode(session.ErrChallengeTriesExceeded, pb.RpcAccountLocalLinkSolveChallengeResponseError_CHALLENGE_ATTEMPTS_EXCEEDED),
		errToCode(session.ErrChallengeAttemptsExceeded, pb.RpcAccountLocalLinkSolveChallengeResponseError_CHALLENGE_ATTEMPTS_EXCEEDED),
		errToCode(session.ErrChallengeSolutionWrong, pb.RpcAccountLocalLinkSolveChallengeResponseError_INCORRECT_ANSWER),
		errToCode(session.ErrChallengeIdNotFound, pb.RpcAccountLocalLinkSolveChallengeResponseError_INVALID_CHALLENGE_ID),
		// The human has not answered the prompt yet. Distinct from a wrong
		// answer and from a bad id: pairing is mid-flight and the client
		// should wait, not retry with another guess or report a failure.
		errToCode(session.ErrChallengeNotApproved, pb.RpcAccountLocalLinkSolveChallengeResponseError_CHALLENGE_NOT_APPROVED),
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountLocalLinkSolveChallengeResponseError_ACCOUNT_IS_NOT_RUNNING),
	)
}

func (mw *Middleware) AccountLocalLinkSolveChallenge(_ context.Context, req *pb.RpcAccountLocalLinkSolveChallengeRequest) *pb.RpcAccountLocalLinkSolveChallengeResponse {
	token, appKey, grant, err := mw.applicationService.LinkLocalSolveChallenge(req)
	code := accountLocalLinkSolveChallengeErrorCode(err)
	return &pb.RpcAccountLocalLinkSolveChallengeResponse{
		SessionToken: token,
		AppKey:       appKey,
		Grant:        grant,
		Error: &pb.RpcAccountLocalLinkSolveChallengeResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountLocalLinkCreateApp(_ context.Context, req *pb.RpcAccountLocalLinkCreateAppRequest) *pb.RpcAccountLocalLinkCreateAppResponse {
	appKey, err := mw.applicationService.LinkLocalCreateApp(req)
	code := mapErrorCode(err,
		errToCode(session.ErrInvalidScope, pb.RpcAccountLocalLinkCreateAppResponseError_BAD_INPUT),
		errToCode(walletComp.ErrInvalidGrant, pb.RpcAccountLocalLinkCreateAppResponseError_BAD_INPUT),
		errToCode(application.ErrBadInput, pb.RpcAccountLocalLinkCreateAppResponseError_BAD_INPUT),
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountLocalLinkCreateAppResponseError_ACCOUNT_IS_NOT_RUNNING),
	)
	return &pb.RpcAccountLocalLinkCreateAppResponse{
		AppKey: appKey,
		Error: &pb.RpcAccountLocalLinkCreateAppResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountLocalLinkUpdateApp(_ context.Context, req *pb.RpcAccountLocalLinkUpdateAppRequest) *pb.RpcAccountLocalLinkUpdateAppResponse {
	err := mw.applicationService.LinkLocalUpdateApp(req)
	code := mapErrorCode(err,
		errToCode(walletComp.ErrAppLinkNotFound, pb.RpcAccountLocalLinkUpdateAppResponseError_NOT_FOUND),
		errToCode(walletComp.ErrInvalidGrant, pb.RpcAccountLocalLinkUpdateAppResponseError_BAD_INPUT),
		errToCode(application.ErrBadInput, pb.RpcAccountLocalLinkUpdateAppResponseError_BAD_INPUT),
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountLocalLinkUpdateAppResponseError_ACCOUNT_IS_NOT_RUNNING),
	)
	return &pb.RpcAccountLocalLinkUpdateAppResponse{
		Error: &pb.RpcAccountLocalLinkUpdateAppResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountLocalLinkListApps(_ context.Context, req *pb.RpcAccountLocalLinkListAppsRequest) *pb.RpcAccountLocalLinkListAppsResponse {
	apps, err := mw.applicationService.LinkLocalListApps()
	code := mapErrorCode(err,
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountLocalLinkListAppsResponseError_ACCOUNT_IS_NOT_RUNNING),
	)

	return &pb.RpcAccountLocalLinkListAppsResponse{
		App: apps,
		Error: &pb.RpcAccountLocalLinkListAppsResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func (mw *Middleware) AccountLocalLinkRevokeApp(_ context.Context, req *pb.RpcAccountLocalLinkRevokeAppRequest) *pb.RpcAccountLocalLinkRevokeAppResponse {
	err := mw.applicationService.LinkLocalRevokeApp(req)
	code := mapErrorCode(err,
		errToCode(walletComp.ErrAppLinkNotFound, pb.RpcAccountLocalLinkRevokeAppResponseError_NOT_FOUND),
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountLocalLinkRevokeAppResponseError_ACCOUNT_IS_NOT_RUNNING),
	)
	return &pb.RpcAccountLocalLinkRevokeAppResponse{
		Error: &pb.RpcAccountLocalLinkRevokeAppResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}

func getClientInfo(ctx context.Context) pb.EventAccountLinkApprovalRequestClientInfo {
	// Browser callers reach the JSON API over HTTP and have no process to
	// inspect; the Origin header is what names them instead.
	origin := localorigin.OriginFromContext(ctx)
	info, ok := grpcprocess.FromContext(ctx)
	if !ok {
		return pb.EventAccountLinkApprovalRequestClientInfo{Origin: origin}
	}
	return pb.EventAccountLinkApprovalRequestClientInfo{
		ProcessName: info.Name,
		ProcessPath: info.Path,
		Origin:      origin,
	}
}

func (mw *Middleware) AccountRecoveryState(_ context.Context, _ *pb.RpcAccountRecoveryStateRequest) *pb.RpcAccountRecoveryStateResponse {
	snapshot, err := mw.applicationService.AccountRecoveryState()
	code := mapErrorCode(err,
		errToCode(application.ErrApplicationIsNotRunning, pb.RpcAccountRecoveryStateResponseError_ACCOUNT_IS_NOT_RUNNING),
	)
	return &pb.RpcAccountRecoveryStateResponse{
		Snapshot: snapshot,
		Error: &pb.RpcAccountRecoveryStateResponseError{
			Code:        code,
			Description: getErrorDescription(err),
		},
	}
}
