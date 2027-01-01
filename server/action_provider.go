package server

import (
	"github.com/artpar/go-guerrilla"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/actions"
	"github.com/daptin/daptin/server/agent"
	"github.com/daptin/daptin/server/hostswitch"
	"github.com/daptin/daptin/server/llm"
	"github.com/daptin/daptin/server/media"
	"github.com/daptin/daptin/server/resource"
	log "github.com/sirupsen/logrus"
)

type actionPerformerDependencies struct {
	initConfig                   *resource.CmsConfig
	configStore                  *resource.ConfigStore
	cruds                        map[string]*resource.DbResource
	mailDaemon                   *guerrilla.Daemon
	hostSwitch                   hostswitch.HostSwitch
	certificateManager           *resource.CertificateManager
	integrationRuntimeInstanceID string
	llmGateway                   *llm.Gateway
	mailStatusSnapshot           func() interface{}
	agentService                 *agent.Service
	rtcService                   func() *resource.RTCService
	mediaService                 *media.Service
	restart                      *resource.RuntimeRestart
}

func getActionPerformers(deps actionPerformerDependencies) []actionresponse.ActionPerformerInterface {
	initConfig, configStore, cruds := deps.initConfig, deps.configStore, deps.cruds
	log.Tracef("GetActionPerformers")
	transaction, err := cruds["world"].Connection().Beginx()
	resource.CheckErr(err, "Failed to begin transaction [14]")
	if err != nil {
		return nil
	}
	defer transaction.Commit()

	performers := make([]actionresponse.ActionPerformerInterface, 0)
	performers = append(performers, actions.NewDocumentActionPerformers()...)
	for _, control := range []struct{ table, name string }{{"rtc_room", "join"}, {"rtc_room", "close"}, {"rtc_session", "close"}, {"rtc_session", "publish"}, {"rtc_session", "subscribe"}, {"rtc_stream", "mute"}, {"rtc_stream", "unmute"}, {"rtc_stream", "unpublish"}, {"rtc_sub", "unsubscribe"}, {"rtc_room", "kick"}, {"rtc_room", "unpublish"}, {"rtc_session", "bind"}, {"rtc_link", "unbind"}, {"rtc_session", "send_file"}, {"rtc_file", "cancel"}, {"rtc_sub", "quality"}, {"rtc_session", "connect"}, {"rtc_session", "disconnect"}, {"rtc_session", "share"}, {"rtc_src", "start"}, {"rtc_src", "stop"}} {
		performers = append(performers, resource.NewRTCAction(deps.rtcService, control.table, control.name))
	}
	for _, control := range []struct{ table, name string }{{"rtc_session", "snapshot"}, {"rtc_session", "observe"}, {"rtc_session", "transcribe"}, {"document", "transcribe"}, {"rtc_stream", "snapshot"}, {"rtc_stream", "observe"}, {"rtc_stream", "transcribe"}, {"rtc_stream", "captions"}, {"media_job", "process"}, {"media_job", "cancel"}, {"media_job", "stop"}, {"rtc_session", "record"}} {
		performers = append(performers, media.NewAction(deps.mediaService, control.table, control.name))
	}
	performers = append(performers, resource.NewSchemaUploadAction(schemaInstaller(cruds, configStore), cruds["world"]), schemaValidationAction{})
	performers = append(performers, resource.NewRequireCurrentMembershipAction())
	performers = append(performers, resource.NewCalendarShareAction(cruds))
	for _, name := range []string{"set_calendar", "slots", "reserve", "lookup_attempt", "fence_attempt", "status", "cancel", "reschedule"} {
		performers = append(performers, resource.NewBookableAction(cruds, name))
	}
	performers = append(performers, resource.NewAddressBookShareAction(cruds))
	performers = append(performers, resource.NewCalendarDiscoverAction(cruds))
	performers = append(performers, resource.NewCalendarShareCapabilitiesAction(cruds))
	performers = append(performers, resource.NewCalendarPrepareSharingAction(cruds))
	performers = append(performers, resource.NewCalendarListSharesAction(cruds))
	performers = append(performers, resource.NewCalendarEventCapabilitiesAction(cruds))
	performers = append(performers, resource.NewCalendarSplitAction(cruds))
	performers = append(performers, resource.NewITIPProcessMailAction(cruds))
	performers = append(performers, resource.NewITIPAcknowledgeAction(cruds))
	performers = append(performers, resource.NewITIPDeliveryStatusAction(cruds))
	performers = append(performers, resource.NewITIPReconcileDeliveryAction(cruds))

	becomeAdminPerformer, err := actions.NewBecomeAdminPerformer(cruds, deps.restart)
	resource.CheckErr(err, "Failed to create become admin performer")
	performers = append(performers, becomeAdminPerformer)

	restartPerformer, err := actions.NewRestartSystemPerformer(deps.restart, cruds[resource.RestartAttemptTable], cruds["world"].PubSub)
	resource.CheckErr(err, "Failed to create restart performer")
	performers = append(performers, restartPerformer, actions.NewRestartAttemptStatusPerformer(deps.restart))

	cloudStoreFileImportPerformer, err := actions.NewImportCloudStoreFilesPerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create cloudStoreFileImportPerformer")
	performers = append(performers, cloudStoreFileImportPerformer)

	otpGenerateActionPerformer, err := actions.NewOtpGenerateActionPerformer(cruds, configStore, transaction)
	resource.CheckErr(err, "Failed to create otp generator")
	performers = append(performers, otpGenerateActionPerformer)

	otpLoginVerifyActionPerformer, err := actions.NewOtpLoginVerifyActionPerformer(cruds, configStore, transaction)
	resource.CheckErr(err, "Failed to create otp verify performer")
	performers = append(performers, otpLoginVerifyActionPerformer)

	renderTempalteActionPerformer, err := actions.NewRenderTemplateActionPerformer(cruds, configStore, transaction)
	resource.CheckErr(err, "Failed to create render template performer")
	performers = append(performers, renderTempalteActionPerformer)

	makeResponsePerformer, err := actions.NewMakeResponsePerformer()
	resource.CheckErr(err, "Failed to create make response performer")
	performers = append(performers, makeResponsePerformer)

	downloadConfigPerformer, err := actions.NewDownloadCmsConfigPerformer(initConfig)
	resource.CheckErr(err, "Failed to create download config performer")
	performers = append(performers, downloadConfigPerformer)

	exportDataPerformer, err := actions.NewExportDataPerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create data export performer")
	performers = append(performers, exportDataPerformer)

	exportCsvDataPerformer, err := actions.NewExportCsvDataPerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create csv data export performer")
	performers = append(performers, exportCsvDataPerformer)

	importDataPerformer, err := actions.NewImportDataPerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create data import performer")
	performers = append(performers, importDataPerformer)

	oauth2redirect, err := actions.NewOauthLoginBeginActionPerformer(initConfig, cruds, configStore, transaction)
	resource.CheckErr(err, "Failed to create oauth2 request performer")
	performers = append(performers, oauth2redirect)

	oauth2response, err := actions.NewOauthLoginResponseActionPerformer(initConfig, cruds, configStore, transaction)
	resource.CheckErr(err, "Failed to create oauth2 response handler")
	performers = append(performers, oauth2response)

	storeSyncAction, err := actions.NewSyncSiteStorageActionPerformer(cruds)
	resource.CheckErr(err, "Failed to site sync action performer")
	performers = append(performers, storeSyncAction)

	columnStoreSyncAction, err := actions.NewSyncColumnStorageActionPerformer(cruds)
	resource.CheckErr(err, "Failed to create column storage sync performer")
	performers = append(performers, columnStoreSyncAction)

	performers = append(performers, actions.NewCloudStoreReadCheckActionPerformer(cruds))

	cloudStoreFileListActionPerformer, err := actions.NewCloudStoreFileListActionPerformer(cruds)
	resource.CheckErr(err, "Failed to create cloudStoreFileListActionPerformer")
	performers = append(performers, cloudStoreFileListActionPerformer)

	cloudStoreFileGetActionPerformer, err := actions.NewCloudStoreFileGetActionPerformer(cruds)
	resource.CheckErr(err, "Failed to create cloudStoreFileGetActionPerformer")
	performers = append(performers, cloudStoreFileGetActionPerformer)

	cloudStoreFileDeleteActionPerformer, err := actions.NewCloudStoreFileDeleteActionPerformer(cruds)
	resource.CheckErr(err, "Failed to create cloudStoreFileDeleteActionPerformer")
	performers = append(performers, cloudStoreFileDeleteActionPerformer)

	oauthProfileExchangePerformer, err := actions.NewOuathProfileExchangePerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create oauth2 profile exchange handler")
	performers = append(performers, oauthProfileExchangePerformer)

	generateJwtPerformer, err := actions.NewGenerateJwtTokenPerformer(configStore, cruds, transaction)
	resource.CheckErr(err, "Failed to create generate jwt performer")
	performers = append(performers, generateJwtPerformer)

	NewNetworkRequestPerformer, err := actions.NewNetworkRequestPerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create generate network request performer")
	performers = append(performers, NewNetworkRequestPerformer)

	llmChatPerformer, err := actions.NewLLMChatPerformer(cruds, deps.llmGateway)
	resource.CheckErr(err, "Failed to create LLM chat performer")
	performers = append(performers, llmChatPerformer)

	llmDecisionPerformer, err := actions.NewLLMDecisionPerformer(cruds, deps.llmGateway)
	resource.CheckErr(err, "Failed to create LLM decision performer")
	performers = append(performers, llmDecisionPerformer)

	llmEmbeddingPerformer, err := actions.NewLLMEmbeddingPerformer(cruds, deps.llmGateway)
	resource.CheckErr(err, "Failed to create LLM embedding performer")
	performers = append(performers, llmEmbeddingPerformer)

	randomDataGenerator, err := actions.NewRandomDataGeneratePerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create random data generator")
	performers = append(performers, randomDataGenerator)

	oauth2tokenGenerator, err := actions.NewGenerateOauth2TokenPerformer(configStore, cruds)
	resource.CheckErr(err, "Failed to create oauth2 token generator")
	performers = append(performers, oauth2tokenGenerator)

	oauthClientRegisterPerformer, err := actions.NewOAuthClientRegisterPerformer(cruds)
	resource.CheckErr(err, "Failed to create oauth client register performer")
	performers = append(performers, oauthClientRegisterPerformer)

	oauthClientUpdatePerformer, err := actions.NewOAuthClientUpdatePerformer(cruds)
	resource.CheckErr(err, "Failed to create oauth client update performer")
	performers = append(performers, oauthClientUpdatePerformer)

	oauthClientRotateSecretPerformer, err := actions.NewOAuthClientRotateSecretPerformer(cruds)
	resource.CheckErr(err, "Failed to create oauth client rotate secret performer")
	performers = append(performers, oauthClientRotateSecretPerformer)

	oauthClientDisablePerformer, err := actions.NewOAuthClientDisablePerformer(cruds)
	resource.CheckErr(err, "Failed to create oauth client disable performer")
	performers = append(performers, oauthClientDisablePerformer)

	oauthClientEnablePerformer, err := actions.NewOAuthClientEnablePerformer(cruds)
	resource.CheckErr(err, "Failed to create oauth client enable performer")
	performers = append(performers, oauthClientEnablePerformer)

	oauthClientRevokeTokensPerformer, err := actions.NewOAuthClientRevokeTokensPerformer(cruds)
	resource.CheckErr(err, "Failed to create oauth client revoke tokens performer")
	performers = append(performers, oauthClientRevokeTokensPerformer)

	//marketplacePackage, err := resource.NewMarketplacePackageInstaller(initConfig, cruds)
	//resource.CheckErr(err, "Failed to create marketplace package install performer")
	//performers = append(performers, marketplacePackage)

	mailServerSync, err := actions.NewMailServersSyncActionPerformer(cruds, deps.mailDaemon, deps.certificateManager)
	resource.CheckErr(err, "Failed to create mail server sync performer")
	performers = append(performers, mailServerSync)

	mailSendAction, err := actions.NewMailSendActionPerformer(cruds, deps.mailDaemon, deps.certificateManager)
	resource.CheckErr(err, "Failed to create mail send performer")
	performers = append(performers, mailSendAction)

	mailboxStatusAction, err := actions.NewMailboxStatusActionPerformer(cruds)
	resource.CheckErr(err, "Failed to create mailbox status performer")
	performers = append(performers, mailboxStatusAction)

	mailUnpackAction, err := actions.NewMailUnpackActionPerformer(cruds)
	resource.CheckErr(err, "Failed to create mail unpack performer")
	performers = append(performers, mailUnpackAction)
	mailReadAction, err := actions.NewMailReadActionPerformer(cruds)
	resource.CheckErr(err, "Failed to create mail read performer")
	performers = append(performers, mailReadAction)
	for _, operation := range []string{"save", "status", "delete"} {
		mailDraftAction, err := actions.NewMailDraftActionPerformer(cruds, operation)
		resource.CheckErr(err, "Failed to create mail draft performer")
		performers = append(performers, mailDraftAction)
	}

	for _, operation := range []string{"submit", "status"} {
		performer, err := actions.NewMailSubmissionActionPerformer(cruds, deps.certificateManager, operation)
		resource.CheckErr(err, "Failed to create mail submission performer")
		performers = append(performers, performer)
	}
	for family, operations := range map[string][]string{"message": {"state", "flags", "move", "archive", "trash", "delete"}, "folder": {"create", "rename", "delete"}} {
		for _, operation := range operations {
			performer, err := actions.NewMailOperationActionPerformer(cruds, family, operation)
			resource.CheckErr(err, "Failed to create mail operation performer")
			performers = append(performers, performer)
		}
	}
	outboxProcessPerformer, err := actions.NewOutboxProcessActionPerformer(cruds)
	resource.CheckErr(err, "Failed to create outbox process performer")
	performers = append(performers, outboxProcessPerformer)

	dataExchangeExecutionProcessPerformer, err := actions.NewDataExchangeExecutionProcessPerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create data exchange execution processor")
	performers = append(performers, dataExchangeExecutionProcessPerformer)

	dataExchangeExecutionRetryPerformer, err := actions.NewDataExchangeExecutionRetryPerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create data exchange execution retry performer")
	performers = append(performers, dataExchangeExecutionRetryPerformer)

	awsMailSendActionPerformer, err := actions.NewAwsMailSendActionPerformer(cruds, deps.mailDaemon, configStore, transaction)
	resource.CheckErr(err, "Failed to create mail send performer")
	performers = append(performers, awsMailSendActionPerformer)

	xlsUploadPerformer, err := actions.NewUploadFileToEntityPerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create xls upload performer")
	performers = append(performers, xlsUploadPerformer)

	actionTransactionPerformer, err := actions.NewActionCommitTransactionPerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create action Transaction Performer")
	performers = append(performers, actionTransactionPerformer)

	csvUploadPerformer, err := actions.NewUploadCsvFileToEntityPerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create csv upload performer")
	performers = append(performers, csvUploadPerformer)

	columnDeletePerformer, err := actions.NewDeleteWorldColumnPerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create column delete performer")
	performers = append(performers, columnDeletePerformer)

	tableDeletePerformer, err := actions.NewDeleteWorldPerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create table delete performer")
	performers = append(performers, tableDeletePerformer)

	columnRenamePerformer, err := actions.NewRenameWorldColumnPerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create column rename performer")
	performers = append(performers, columnRenamePerformer)

	randomValueGeneratePerformer, err := actions.NewRandomValueGeneratePerformer()
	resource.CheckErr(err, "Failed to create random value generate performer")
	performers = append(performers, randomValueGeneratePerformer)

	enableGraphqlPerformer, err := actions.NewGraphqlEnablePerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create enable graphql performer")
	performers = append(performers, enableGraphqlPerformer)

	commandExecutePerformer, err := actions.NewCommandExecuteActionPerformer(cruds)
	resource.CheckErr(err, "Failed to create command execute performer")
	performers = append(performers, commandExecutePerformer)

	fileUploadPerformer, err := actions.NewFileUploadActionPerformer(cruds)
	resource.CheckErr(err, "Failed to create restart performer")
	performers = append(performers, fileUploadPerformer)

	cloudStoreFolderCreateActionPerformer, err := actions.NewCloudStoreFolderCreateActionPerformer(cruds)
	resource.CheckErr(err, "Failed to create cloudStoreFolderCreateActionPerformer")
	performers = append(performers, cloudStoreFolderCreateActionPerformer)

	cloudStorePathMoveActionPerformer, err := actions.NewCloudStorePathMoveActionPerformer(cruds)
	resource.CheckErr(err, "Failed to create cloudStorePathMoveActionPerformer")
	performers = append(performers, cloudStorePathMoveActionPerformer)

	cloudStoreSiteCreateActionPerformer, err := actions.NewCloudStoreSiteCreateActionPerformer(cruds)
	resource.CheckErr(err, "Failed to create cloudStoreSiteCreateActionPerformer")
	performers = append(performers, cloudStoreSiteCreateActionPerformer)

	acmeTlsCertificateGenerateActionPerformer, err := actions.NewAcmeTlsCertificateGenerateActionPerformer(cruds, configStore, deps.hostSwitch.HandlerMap["api"], transaction)
	resource.CheckErr(err, "Failed to create acme tls certificate generator")
	performers = append(performers, acmeTlsCertificateGenerateActionPerformer)

	selfTlsCertificateGenerateActionPerformer, err := actions.NewSelfTlsCertificateGenerateActionPerformer(cruds, configStore, deps.certificateManager, transaction)
	resource.CheckErr(err, "Failed to create self tls certificate generator")
	performers = append(performers, selfTlsCertificateGenerateActionPerformer)

	integrationInstallationPerformer, err := actions.NewIntegrationInstallationPerformer(initConfig, cruds, configStore, transaction, deps.integrationRuntimeInstanceID)
	resource.CheckErr(err, "Failed to create integration installation performer")
	performers = append(performers, integrationInstallationPerformer)

	integrations, err := cruds["world"].GetActiveIntegrations(transaction)
	if err == nil {

		for _, integration := range integrations {

			performer, err := actions.NewIntegrationActionPerformer(integration, initConfig, cruds, configStore, transaction)

			if err != nil {

				log.Printf("Failed to create integration action performer for: %v", integration.Name)
				continue
			}

			performers = append(performers, performer)

		}

	}
	publishToTopicPerformer, err := actions.NewPublishToTopicPerformer(initConfig, cruds)
	resource.CheckErr(err, "Failed to create publish to topic performer")
	performers = append(performers, publishToTopicPerformer)
	mailStatusPerformer, err := actions.NewMailServiceStatusActionPerformer(cruds, deps.mailStatusSnapshot)
	resource.CheckErr(err, "Failed to create mail service status performer")
	performers = append(performers, mailStatusPerformer)
	performers = append(performers, deps.agentService.Performers()...)

	log.Tracef("Completed GetActionPerformers")

	for _, performer := range performers {
		resource.RegisterGlobalActionHandler(performer.Name(), performer)
	}

	return performers
}
