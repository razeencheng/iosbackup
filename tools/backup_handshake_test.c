/* Exercise patched idevicebackup2 service initialization and error handling
 * against fake lockdown/NP/AFC/mobilebackup2 calls, without a real device.
 * Compile in the pinned libimobiledevice build tree with its normal libraries. */
#define main upstream_backup_main
#define lockdownd_client_new_with_handshake test_lockdownd_client_new_with_handshake
#define lockdownd_start_service test_lockdownd_start_service
#define lockdownd_start_service_with_escrow_bag test_lockdownd_start_service_with_escrow_bag
#define lockdownd_service_descriptor_free test_lockdownd_service_descriptor_free
#define lockdownd_client_free test_lockdownd_client_free
#define np_client_new test_np_client_new
#define np_set_notify_callback test_np_set_notify_callback
#define np_observe_notifications test_np_observe_notifications
#define np_post_notification test_np_post_notification
#define np_client_free test_np_client_free
#define afc_client_new test_afc_client_new
#define afc_client_free test_afc_client_free
#define mobilebackup2_client_new test_mobilebackup2_client_new
#define mobilebackup2_version_exchange test_mobilebackup2_version_exchange
#define mobilebackup2_client_free test_mobilebackup2_client_free
#include "idevicebackup2.c"
#undef main
#undef lockdownd_client_new_with_handshake
#undef lockdownd_start_service
#undef lockdownd_start_service_with_escrow_bag
#undef lockdownd_service_descriptor_free
#undef lockdownd_client_free
#undef np_client_new
#undef np_set_notify_callback
#undef np_observe_notifications
#undef np_post_notification
#undef np_client_free
#undef afc_client_new
#undef afc_client_free
#undef mobilebackup2_client_new
#undef mobilebackup2_version_exchange
#undef mobilebackup2_client_free

#undef NDEBUG
#include <assert.h>

static struct {
	lockdownd_error_t ld_handshake_ret;
	lockdownd_error_t np_start_ret;
	uint16_t np_port;
	int np_null_service;
	np_error_t np_new_ret;
	int np_new_leave_null;
	np_error_t np_cb_ret;
	np_error_t np_obs_ret;

	lockdownd_error_t afc_start_ret;
	uint16_t afc_port;
	int afc_null_service;
	afc_error_t afc_new_ret;
	int afc_new_leave_null;

	lockdownd_error_t mb2_start_ret;
	uint16_t mb2_port;
	uint8_t mb2_ssl;
	int mb2_null_service;
	mobilebackup2_error_t mb2_new_ret;
	int mb2_new_leave_null;
	mobilebackup2_error_t mb2_hello_ret;
	double mb2_remote_version;

	int service_allocs;
	int service_frees;
	int lockdown_frees;
	int np_new_calls;
	int np_cb_calls;
	int np_obs_calls;
	int np_seq;
	int np_obs_order;
	int np_cb_order;
	int np_post_calls;
	int np_frees;
	int afc_new_calls;
	int afc_frees;
	int mb2_new_calls;
	int mb2_hello_calls;
	int mb2_frees;
} st;

static int fake_device_sentinel;
static int fake_lockdown_sentinel;
static int fake_np_sentinel;
static int fake_afc_sentinel;
static int fake_mb2_sentinel;

static void reset_state(void)
{
	memset(&st, 0, sizeof(st));
	st.ld_handshake_ret = LOCKDOWN_E_SUCCESS;
	st.np_start_ret = LOCKDOWN_E_SUCCESS;
	st.np_port = 50001;
	st.np_new_ret = NP_E_SUCCESS;
	st.np_cb_ret = NP_E_SUCCESS;
	st.np_obs_ret = NP_E_SUCCESS;
	st.afc_start_ret = LOCKDOWN_E_SUCCESS;
	st.afc_port = 50002;
	st.afc_new_ret = AFC_E_SUCCESS;
	st.mb2_start_ret = LOCKDOWN_E_SUCCESS;
	st.mb2_port = 50003;
	st.mb2_ssl = 1;
	st.mb2_new_ret = MOBILEBACKUP2_E_SUCCESS;
	st.mb2_hello_ret = MOBILEBACKUP2_E_SUCCESS;
	st.mb2_remote_version = 2.1;
}

static lockdownd_service_descriptor_t alloc_service(const char *id, uint16_t port, uint8_t ssl)
{
	lockdownd_service_descriptor_t desc = (lockdownd_service_descriptor_t)calloc(1, sizeof(struct lockdownd_service_descriptor));
	assert(desc);
	desc->port = port;
	desc->ssl_enabled = ssl;
	desc->identifier = strdup(id);
	st.service_allocs++;
	return desc;
}

lockdownd_error_t test_lockdownd_client_new_with_handshake(idevice_t device, lockdownd_client_t *client, const char *label)
{
	(void)device;
	(void)label;
	if (st.ld_handshake_ret == LOCKDOWN_E_SUCCESS) {
		*client = (lockdownd_client_t)&fake_lockdown_sentinel;
	}
	return st.ld_handshake_ret;
}

lockdownd_error_t test_lockdownd_start_service(lockdownd_client_t client, const char *identifier, lockdownd_service_descriptor_t *service)
{
	(void)client;
	*service = NULL;
	if (!strcmp(identifier, NP_SERVICE_NAME)) {
		if (!st.np_null_service && st.np_start_ret == LOCKDOWN_E_SUCCESS) {
			*service = alloc_service(identifier, st.np_port, 1);
		}
		return st.np_start_ret;
	}
	if (!strcmp(identifier, AFC_SERVICE_NAME)) {
		if (!st.afc_null_service && st.afc_start_ret == LOCKDOWN_E_SUCCESS) {
			*service = alloc_service(identifier, st.afc_port, 1);
		}
		return st.afc_start_ret;
	}
	return LOCKDOWN_E_INVALID_SERVICE;
}

lockdownd_error_t test_lockdownd_start_service_with_escrow_bag(lockdownd_client_t client, const char *identifier, lockdownd_service_descriptor_t *service)
{
	(void)client;
	*service = NULL;
	assert(!strcmp(identifier, MOBILEBACKUP2_SERVICE_NAME));
	if (!st.mb2_null_service && st.mb2_start_ret == LOCKDOWN_E_SUCCESS) {
		*service = alloc_service(identifier, st.mb2_port, st.mb2_ssl);
	}
	return st.mb2_start_ret;
}

lockdownd_error_t test_lockdownd_service_descriptor_free(lockdownd_service_descriptor_t service)
{
	if (!service) {
		return LOCKDOWN_E_SUCCESS;
	}
	st.service_frees++;
	free(service->identifier);
	free(service);
	return LOCKDOWN_E_SUCCESS;
}

lockdownd_error_t test_lockdownd_client_free(lockdownd_client_t client)
{
	assert(client == (lockdownd_client_t)&fake_lockdown_sentinel);
	st.lockdown_frees++;
	return LOCKDOWN_E_SUCCESS;
}

np_error_t test_np_client_new(idevice_t device, lockdownd_service_descriptor_t service, np_client_t *client)
{
	(void)device;
	assert(service && service->port > 0);
	st.np_new_calls++;
	if (st.np_new_ret == NP_E_SUCCESS && !st.np_new_leave_null) {
		*client = (np_client_t)&fake_np_sentinel;
	}
	return st.np_new_ret;
}

np_error_t test_np_set_notify_callback(np_client_t client, np_notify_cb_t notify_cb_fn, void *user_data)
{
	(void)notify_cb_fn;
	(void)user_data;
	assert(client == (np_client_t)&fake_np_sentinel);
	st.np_cb_calls++;
	st.np_cb_order = ++st.np_seq;
	return st.np_cb_ret;
}

np_error_t test_np_observe_notifications(np_client_t client, const char **notification_spec)
{
	assert(notification_spec != NULL && notification_spec[0] != NULL);
	assert(client == (np_client_t)&fake_np_sentinel);
	st.np_obs_calls++;
	st.np_obs_order = ++st.np_seq;
	return st.np_obs_ret;
}

np_error_t test_np_post_notification(np_client_t client, const char *notification)
{
	(void)notification;
	assert(client == (np_client_t)&fake_np_sentinel);
	st.np_post_calls++;
	return NP_E_SUCCESS;
}

np_error_t test_np_client_free(np_client_t client)
{
	assert(client == (np_client_t)&fake_np_sentinel);
	st.np_frees++;
	return NP_E_SUCCESS;
}

afc_error_t test_afc_client_new(idevice_t device, lockdownd_service_descriptor_t service, afc_client_t *client)
{
	(void)device;
	assert(service && service->port > 0);
	st.afc_new_calls++;
	if (st.afc_new_ret == AFC_E_SUCCESS && !st.afc_new_leave_null) {
		*client = (afc_client_t)&fake_afc_sentinel;
	}
	return st.afc_new_ret;
}

afc_error_t test_afc_client_free(afc_client_t client)
{
	assert(client == (afc_client_t)&fake_afc_sentinel);
	st.afc_frees++;
	return AFC_E_SUCCESS;
}

mobilebackup2_error_t test_mobilebackup2_client_new(idevice_t device, lockdownd_service_descriptor_t service, mobilebackup2_client_t *client)
{
	(void)device;
	assert(service && service->port > 0);
	st.mb2_new_calls++;
	if (st.mb2_new_ret == MOBILEBACKUP2_E_SUCCESS && !st.mb2_new_leave_null) {
		*client = (mobilebackup2_client_t)&fake_mb2_sentinel;
	}
	return st.mb2_new_ret;
}

mobilebackup2_error_t test_mobilebackup2_version_exchange(mobilebackup2_client_t client, double local_versions[], char count, double *remote_version)
{
	assert(client == (mobilebackup2_client_t)&fake_mb2_sentinel);
	assert(count == 2 && local_versions[0] == 2.0 && local_versions[1] == 2.1);
	st.mb2_hello_calls++;
	if (st.mb2_hello_ret == MOBILEBACKUP2_E_SUCCESS && remote_version) {
		*remote_version = st.mb2_remote_version;
	}
	return st.mb2_hello_ret;
}

mobilebackup2_error_t test_mobilebackup2_client_free(mobilebackup2_client_t client)
{
	assert(client == (mobilebackup2_client_t)&fake_mb2_sentinel);
	st.mb2_frees++;
	return MOBILEBACKUP2_E_SUCCESS;
}

static int run_init_capturing_io(int cmd, char *outbuf, size_t outbuf_len, char *errbuf, size_t errbuf_len,
	np_client_t *np_out, afc_client_t *afc_out, mobilebackup2_client_t *mb2_out, double *remote_ver)
{
	FILE *cap_out = tmpfile();
	FILE *cap_err = tmpfile();
	assert(cap_out && cap_err);
	int saved_out = dup(STDOUT_FILENO);
	int saved_err = dup(STDERR_FILENO);
	assert(saved_out >= 0 && dup2(fileno(cap_out), STDOUT_FILENO) >= 0);
	assert(saved_err >= 0 && dup2(fileno(cap_err), STDERR_FILENO) >= 0);

	lockdownd_client_t lockdown = (lockdownd_client_t)&fake_lockdown_sentinel;
	*np_out = NULL;
	*afc_out = NULL;
	*mb2_out = NULL;
	int rc = iosbk_init_backup_services((idevice_t)&fake_device_sentinel, &lockdown, cmd, np_out, afc_out, mb2_out, remote_ver);
	assert(lockdown == NULL);

	fflush(stdout);
	fflush(stderr);
	rewind(cap_out);
	rewind(cap_err);
	if (outbuf && outbuf_len > 0) {
		memset(outbuf, 0, outbuf_len);
		size_t n = fread(outbuf, 1, outbuf_len - 1, cap_out);
		outbuf[n] = '\0';
	}
	if (errbuf && errbuf_len > 0) {
		memset(errbuf, 0, errbuf_len);
		size_t n = fread(errbuf, 1, errbuf_len - 1, cap_err);
		errbuf[n] = '\0';
	}

	assert(dup2(saved_out, STDOUT_FILENO) >= 0);
	assert(dup2(saved_err, STDERR_FILENO) >= 0);
	close(saved_out);
	close(saved_err);
	fclose(cap_out);
	fclose(cap_err);
	return rc;
}

int main(void)
{
	char outbuf[4096];
	char errbuf[4096];
	np_client_t np = NULL;
	afc_client_t afc = NULL;
	mobilebackup2_client_t mb2 = NULL;
	double remote_ver = 0.0;

	/* 1. mobilebackup2_client_new errors must NOT fall through to version_exchange(-1). */
	mobilebackup2_error_t mb2_errors[] = {
		MOBILEBACKUP2_E_MUX_ERROR,
		MOBILEBACKUP2_E_SSL_ERROR,
		MOBILEBACKUP2_E_RECEIVE_TIMEOUT,
		MOBILEBACKUP2_E_BAD_VERSION,
		MOBILEBACKUP2_E_UNKNOWN_ERROR
	};
	for (size_t i = 0; i < sizeof(mb2_errors) / sizeof(mb2_errors[0]); i++) {
		reset_state();
		st.mb2_new_ret = mb2_errors[i];
		int rc = run_init_capturing_io(CMD_BACKUP, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver);
		assert(rc == -1);
		assert(st.mb2_new_calls == 1);
		assert(st.mb2_hello_calls == 0);
		assert(st.service_allocs == st.service_frees && st.service_frees == 3);
		assert(st.lockdown_frees == 1);
		assert(st.np_frees == 1 && st.afc_frees == 1 && st.mb2_frees == 0);
		assert(np == NULL && afc == NULL && mb2 == NULL);
		char expected[128];
		snprintf(expected, sizeof(expected), "Could not initialize mobilebackup2 client, error code %d", (int)mb2_errors[i]);
		assert(strstr(errbuf, expected) != NULL);
	}

	/* 2. mobilebackup2_client_new returning SUCCESS with NULL output is handled safely. */
	reset_state();
	st.mb2_new_leave_null = 1;
	assert(run_init_capturing_io(CMD_BACKUP, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == -1);
	assert(st.mb2_hello_calls == 0);
	assert(st.service_allocs == st.service_frees);
	assert(st.lockdown_frees == 1 && st.np_frees == 1 && st.afc_frees == 1 && st.mb2_frees == 0);
	assert(strstr(errbuf, "error code -256") != NULL);

	/* 3. Hello version_exchange errors (-7, -8) are preserved and clean up mobilebackup2. */
	mobilebackup2_error_t hello_errors[] = { MOBILEBACKUP2_E_REPLY_NOT_OK, MOBILEBACKUP2_E_NO_COMMON_VERSION };
	for (size_t i = 0; i < sizeof(hello_errors) / sizeof(hello_errors[0]); i++) {
		reset_state();
		st.mb2_hello_ret = hello_errors[i];
		assert(run_init_capturing_io(CMD_BACKUP, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == -1);
		assert(st.mb2_hello_calls == 1);
		assert(st.service_allocs == st.service_frees);
		assert(st.lockdown_frees == 1 && st.np_frees == 1 && st.afc_frees == 1 && st.mb2_frees == 1);
	}

	/* 4. Full success path for CMD_BACKUP observes notifications BEFORE starting callback thread. */
	reset_state();
	remote_ver = 0.0;
	assert(run_init_capturing_io(CMD_BACKUP, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == 0);
	assert(st.mb2_hello_calls == 1);
	assert(remote_ver == 2.1);
	assert(st.np_obs_order == 1 && st.np_cb_order == 2);
	assert(st.service_allocs == st.service_frees && st.service_frees == 3);
	assert(st.lockdown_frees == 1 && st.np_frees == 0 && st.afc_frees == 0 && st.mb2_frees == 0);
	assert(np != NULL && afc != NULL && mb2 != NULL);

	/* 5. CMD_INFO skips AFC cleanly. */
	reset_state();
	assert(run_init_capturing_io(CMD_INFO, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == 0);
	assert(st.afc_new_calls == 0 && afc == NULL && np != NULL && mb2 != NULL);
	assert(st.service_allocs == st.service_frees && st.service_frees == 2);

	/* 6. CMD_BACKUP NP initialization failures fail fast (port=0, client_new, observe, callback). */
	reset_state();
	st.np_port = 0;
	assert(run_init_capturing_io(CMD_BACKUP, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == -1);
	assert(st.np_new_calls == 0 && st.service_allocs == st.service_frees && st.lockdown_frees == 1);
	assert(strstr(outbuf, ": Success") == NULL);

	reset_state();
	st.np_new_ret = NP_E_CONN_FAILED;
	assert(run_init_capturing_io(CMD_BACKUP, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == -1);
	assert(st.np_obs_calls == 0 && st.np_cb_calls == 0 && st.afc_new_calls == 0 && st.service_allocs == st.service_frees && st.lockdown_frees == 1);

	reset_state();
	st.np_obs_ret = NP_E_UNKNOWN_ERROR;
	assert(run_init_capturing_io(CMD_BACKUP, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == -1);
	assert(st.np_obs_calls == 1 && st.np_cb_calls == 0 && st.afc_new_calls == 0 && st.np_frees == 1 && st.lockdown_frees == 1);

	reset_state();
	st.np_cb_ret = NP_E_UNKNOWN_ERROR;
	assert(run_init_capturing_io(CMD_BACKUP, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == -1);
	assert(st.np_obs_calls == 1 && st.np_cb_calls == 1 && st.afc_new_calls == 0 && st.np_frees == 1 && st.lockdown_frees == 1);

	/* 6b. Non-backup/restore commands (info, list, changepw/encryption, cloud, unback) tolerate NP failures safely. */
	int non_strict_cmds[] = { CMD_INFO, CMD_LIST, CMD_CHANGEPW, CMD_CLOUD, CMD_UNBACK };
	for (size_t i = 0; i < sizeof(non_strict_cmds) / sizeof(non_strict_cmds[0]); i++) {
		reset_state();
		st.np_new_ret = NP_E_CONN_FAILED;
		assert(run_init_capturing_io(non_strict_cmds[i], outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == 0);
		assert(np == NULL && afc == NULL && mb2 != NULL && st.np_frees == 0 && st.service_allocs == st.service_frees);

		reset_state();
		st.np_obs_ret = NP_E_UNKNOWN_ERROR;
		assert(run_init_capturing_io(non_strict_cmds[i], outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == 0);
		assert(np == NULL && afc == NULL && mb2 != NULL && st.np_frees == 1 && st.np_cb_calls == 0);

		reset_state();
		st.np_cb_ret = NP_E_UNKNOWN_ERROR;
		assert(run_init_capturing_io(non_strict_cmds[i], outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == 0);
		assert(np == NULL && afc == NULL && mb2 != NULL && st.np_frees == 1 && st.np_obs_calls == 1);
	}

	/* 6c. CMD_RESTORE also fails fast on NP client/observe/callback setup errors. */
	reset_state();
	st.np_new_ret = NP_E_CONN_FAILED;
	assert(run_init_capturing_io(CMD_RESTORE, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == -1);
	assert(st.np_obs_calls == 0 && st.afc_new_calls == 0 && st.service_allocs == st.service_frees && st.lockdown_frees == 1);

	/* 7. AFC initialization failures (NULL descriptor, port=0, client_new error). */
	reset_state();
	st.afc_null_service = 1;
	assert(run_init_capturing_io(CMD_BACKUP, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == -1);
	assert(st.afc_new_calls == 0 && st.mb2_new_calls == 0 && st.np_frees == 1 && st.lockdown_frees == 1);
	assert(strstr(outbuf, ": Success") == NULL);

	reset_state();
	st.afc_port = 0;
	assert(run_init_capturing_io(CMD_BACKUP, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == -1);
	assert(st.afc_new_calls == 0 && st.service_allocs == st.service_frees && st.np_frees == 1 && st.lockdown_frees == 1);
	assert(strstr(outbuf, ": Success") == NULL);

	reset_state();
	st.afc_new_ret = AFC_E_MUX_ERROR;
	assert(run_init_capturing_io(CMD_BACKUP, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == -1);
	assert(st.mb2_new_calls == 0 && st.service_allocs == st.service_frees && st.np_frees == 1 && st.lockdown_frees == 1);

	/* 8. MB2 StartService port=0 frees descriptor, avoids ": Success", and skips mobilebackup2_client_new. */
	reset_state();
	st.mb2_port = 0;
	assert(run_init_capturing_io(CMD_BACKUP, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == -1);
	assert(st.mb2_new_calls == 0 && st.service_allocs == st.service_frees && st.lockdown_frees == 1 && st.np_frees == 1 && st.afc_frees == 1);
	assert(strstr(outbuf, ": Success") == NULL);

	/* 9. do_post_notification initializes np=NULL and ignores failed np_client_new safely. */
	reset_state();
	st.np_new_ret = NP_E_CONN_FAILED;
	do_post_notification((idevice_t)&fake_device_sentinel, NP_SYNC_WILL_START);
	assert(st.np_new_calls == 1 && st.np_post_calls == 0 && st.np_frees == 0);
	assert(st.service_allocs == st.service_frees && st.lockdown_frees == 1);

	/* 10. Diagnostics disabled by default: no IOSBK_BACKUP_DIAG lines emitted. */
	unsetenv("IOSBK_BACKUP_DIAG");
	reset_state();
	st.mb2_new_ret = MOBILEBACKUP2_E_RECEIVE_TIMEOUT;
	assert(run_init_capturing_io(CMD_BACKUP, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == -1);
	assert(strstr(errbuf, "IOSBK_BACKUP_DIAG") == NULL);

	/* 11. Diagnostics enabled for CMD_BACKUP emit fixed-format non-sensitive stage records including lockdown_release begin. */
	assert(setenv("IOSBK_BACKUP_DIAG", "1", 1) == 0);
	reset_state();
	st.mb2_ssl = 1;
	st.mb2_new_ret = MOBILEBACKUP2_E_RECEIVE_TIMEOUT;
	assert(run_init_capturing_io(CMD_BACKUP, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == -1);
	assert(strstr(errbuf, "IOSBK_BACKUP_DIAG v=1 stage=notification_proxy domain=np result=ok code=0") != NULL);
	assert(strstr(errbuf, "IOSBK_BACKUP_DIAG v=1 stage=afc_init domain=afc result=ok code=0") != NULL);
	assert(strstr(errbuf, "IOSBK_BACKUP_DIAG v=1 stage=start_service domain=lockdown result=ok code=0 ssl_requested=1") != NULL);
	const char *rel_begin = strstr(errbuf, "IOSBK_BACKUP_DIAG v=1 stage=lockdown_release domain=lockdown result=begin code=0");
	const char *rel_ok = strstr(errbuf, "IOSBK_BACKUP_DIAG v=1 stage=lockdown_release domain=lockdown result=ok code=0");
	assert(rel_begin != NULL && rel_ok != NULL && rel_begin < rel_ok);
	assert(strstr(errbuf, "IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=begin code=0 ssl_requested=1") != NULL);
	assert(strstr(errbuf, "IOSBK_BACKUP_DIAG v=1 stage=mobilebackup2_client_new domain=mb2 result=error code=-5 ssl_requested=1") != NULL);
	assert(strstr(errbuf, "EscrowBag") == NULL && strstr(errbuf, "HostID") == NULL);

	/* 12. CMD_INFO must NOT emit IOSBK_BACKUP_DIAG even if IOSBK_BACKUP_DIAG=1 is present. */
	reset_state();
	st.mb2_new_ret = MOBILEBACKUP2_E_RECEIVE_TIMEOUT;
	assert(run_init_capturing_io(CMD_INFO, outbuf, sizeof(outbuf), errbuf, sizeof(errbuf), &np, &afc, &mb2, &remote_ver) == -1);
	assert(strstr(errbuf, "IOSBK_BACKUP_DIAG") == NULL);
	unsetenv("IOSBK_BACKUP_DIAG");

	puts("backup handshake CLI initialization tests passed");
	return 0;
}
