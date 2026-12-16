/* Exercise the real patched libimobiledevice handshake code across service.c,
 * property_list_service.c, device_link_service.c, and mobilebackup2.c against
 * an in-memory fake idevice transport (with real libplist binary framing). */
#define idevice_connect test_idevice_connect
#define idevice_disconnect test_idevice_disconnect
#define idevice_connection_enable_ssl test_idevice_connection_enable_ssl
#define idevice_connection_disable_ssl test_idevice_connection_disable_ssl
#define idevice_connection_disable_bypass_ssl test_idevice_connection_disable_bypass_ssl
#define idevice_connection_send test_idevice_connection_send
#define idevice_connection_receive_timeout test_idevice_connection_receive_timeout
#define idevice_connection_receive test_idevice_connection_receive
#define lockdownd_client_new_with_handshake test_lockdownd_client_new_with_handshake
#define lockdownd_start_service test_lockdownd_start_service
#define lockdownd_client_free test_lockdownd_client_free
#define lockdownd_service_descriptor_free test_lockdownd_service_descriptor_free
#define lockdownd_strerror test_lockdownd_strerror

#include "src/service.c"
#include "src/property_list_service.c"
#include "src/device_link_service.c"
#include "src/mobilebackup2.c"

#undef idevice_connect
#undef idevice_disconnect
#undef idevice_connection_enable_ssl
#undef idevice_connection_disable_ssl
#undef idevice_connection_disable_bypass_ssl
#undef idevice_connection_send
#undef idevice_connection_receive_timeout
#undef idevice_connection_receive
#undef lockdownd_client_new_with_handshake
#undef lockdownd_start_service
#undef lockdownd_client_free
#undef lockdownd_service_descriptor_free
#undef lockdownd_strerror

#undef NDEBUG
#include <assert.h>
#include <stdarg.h>
#include <unistd.h>

/* No-op debug symbols so this test links identically under LIBIMD_ENABLE_DEBUG=0 and 1. */
void debug_info_real(const char *func, const char *file, int line, const char *format, ...)
{
	(void)func; (void)file; (void)line; (void)format;
}
void debug_plist_real(const char *func, const char *file, int line, plist_t plist)
{
	(void)func; (void)file; (void)line; (void)plist;
}
void debug_buffer(const char *data, const int length)
{
	(void)data; (void)length;
}

typedef struct {
	unsigned char *data;
	size_t len;
	size_t pos;
	idevice_error_t err;
} rx_item_t;

static struct {
	idevice_error_t connect_ret;
	idevice_error_t ssl_ret;
	int connect_calls;
	int disconnect_calls;
	int ssl_calls;

	int send_fail_at_call; /* 1-based send call number to fail, 0 = never */
	int send_calls;

	rx_item_t rx[8];
	int rx_count;
	int rx_idx;
} mock;

static int fake_dev;
static int fake_conn;

static void mock_reset(void)
{
	for (int i = 0; i < mock.rx_count; i++) {
		free(mock.rx[i].data);
	}
	memset(&mock, 0, sizeof(mock));
	mock.connect_ret = IDEVICE_E_SUCCESS;
	mock.ssl_ret = IDEVICE_E_SUCCESS;
}

static void mock_push_rx_error(idevice_error_t err)
{
	assert(mock.rx_count < 8);
	mock.rx[mock.rx_count].data = NULL;
	mock.rx[mock.rx_count].len = 0;
	mock.rx[mock.rx_count].pos = 0;
	mock.rx[mock.rx_count].err = err;
	mock.rx_count++;
}

static void mock_push_rx_plist(plist_t pl)
{
	assert(mock.rx_count < 8);
	char *bin = NULL;
	uint32_t bin_len = 0;
	plist_to_bin(pl, &bin, &bin_len);
	assert(bin && bin_len > 0);
	unsigned char *framed = (unsigned char *)malloc(4 + bin_len);
	assert(framed);
	uint32_t nlen = htobe32(bin_len);
	memcpy(framed, &nlen, 4);
	memcpy(framed + 4, bin, bin_len);
	free(bin);
	mock.rx[mock.rx_count].data = framed;
	mock.rx[mock.rx_count].len = 4 + bin_len;
	mock.rx[mock.rx_count].pos = 0;
	mock.rx[mock.rx_count].err = IDEVICE_E_SUCCESS;
	mock.rx_count++;
}

static void mock_push_dl_version(uint64_t maj, uint64_t min)
{
	plist_t arr = plist_new_array();
	plist_array_append_item(arr, plist_new_string("DLMessageVersionExchange"));
	plist_array_append_item(arr, plist_new_uint(maj));
	plist_array_append_item(arr, plist_new_uint(min));
	mock_push_rx_plist(arr);
	plist_free(arr);
}

static void mock_push_dl_ready(void)
{
	plist_t arr = plist_new_array();
	plist_array_append_item(arr, plist_new_string("DLMessageDeviceReady"));
	mock_push_rx_plist(arr);
	plist_free(arr);
}

static void mock_push_mb2_response(uint64_t err_code, int with_proto_ver, double proto_ver)
{
	plist_t dict = plist_new_dict();
	plist_dict_set_item(dict, "MessageName", plist_new_string("Response"));
	plist_dict_set_item(dict, "ErrorCode", plist_new_uint(err_code));
	if (with_proto_ver) {
		plist_dict_set_item(dict, "ProtocolVersion", plist_new_real(proto_ver));
	}
	plist_t arr = plist_new_array();
	plist_array_append_item(arr, plist_new_string("DLMessageProcessMessage"));
	plist_array_append_item(arr, dict);
	mock_push_rx_plist(arr);
	plist_free(arr);
}

idevice_error_t test_idevice_connect(idevice_t device, uint16_t port, idevice_connection_t *connection)
{
	(void)device;
	(void)port;
	mock.connect_calls++;
	if (mock.connect_ret == IDEVICE_E_SUCCESS) {
		*connection = (idevice_connection_t)&fake_conn;
	}
	return mock.connect_ret;
}

idevice_error_t test_idevice_disconnect(idevice_connection_t connection)
{
	assert(connection == (idevice_connection_t)&fake_conn);
	mock.disconnect_calls++;
	return IDEVICE_E_SUCCESS;
}

idevice_error_t test_idevice_connection_enable_ssl(idevice_connection_t connection)
{
	assert(connection == (idevice_connection_t)&fake_conn);
	mock.ssl_calls++;
	return mock.ssl_ret;
}

idevice_error_t test_idevice_connection_disable_ssl(idevice_connection_t connection)
{
	(void)connection;
	return IDEVICE_E_SUCCESS;
}

idevice_error_t test_idevice_connection_disable_bypass_ssl(idevice_connection_t connection, uint8_t sslBypass)
{
	(void)connection; (void)sslBypass;
	return IDEVICE_E_SUCCESS;
}

idevice_error_t test_idevice_connection_send(idevice_connection_t connection, const char *data, uint32_t len, uint32_t *sent_bytes)
{
	(void)connection;
	(void)data;
	mock.send_calls++;
	if (mock.send_fail_at_call > 0 && mock.send_calls >= mock.send_fail_at_call) {
		*sent_bytes = 0;
		return IDEVICE_E_UNKNOWN_ERROR;
	}
	*sent_bytes = len;
	return IDEVICE_E_SUCCESS;
}

idevice_error_t test_idevice_connection_receive_timeout(idevice_connection_t connection, char *data, uint32_t len, uint32_t *recv_bytes, unsigned int timeout)
{
	(void)connection;
	(void)timeout;
	*recv_bytes = 0;
	if (mock.rx_idx >= mock.rx_count) {
		return IDEVICE_E_TIMEOUT;
	}
	rx_item_t *it = &mock.rx[mock.rx_idx];
	if (it->err != IDEVICE_E_SUCCESS) {
		mock.rx_idx++;
		return it->err;
	}
	size_t avail = it->len - it->pos;
	size_t take = len < avail ? len : avail;
	memcpy(data, it->data + it->pos, take);
	it->pos += take;
	*recv_bytes = (uint32_t)take;
	if (it->pos >= it->len) {
		mock.rx_idx++;
	}
	return IDEVICE_E_SUCCESS;
}

idevice_error_t test_idevice_connection_receive(idevice_connection_t connection, char *data, uint32_t len, uint32_t *recv_bytes)
{
	return test_idevice_connection_receive_timeout(connection, data, len, recv_bytes, 30000);
}

lockdownd_error_t test_lockdownd_client_new_with_handshake(idevice_t device, lockdownd_client_t *client, const char *label)
{
	(void)device; (void)client; (void)label;
	return LOCKDOWN_E_UNKNOWN_ERROR;
}
lockdownd_error_t test_lockdownd_start_service(lockdownd_client_t client, const char *identifier, lockdownd_service_descriptor_t *service)
{
	(void)client; (void)identifier; (void)service;
	return LOCKDOWN_E_UNKNOWN_ERROR;
}
lockdownd_error_t test_lockdownd_client_free(lockdownd_client_t client)
{
	(void)client;
	return LOCKDOWN_E_SUCCESS;
}
lockdownd_error_t test_lockdownd_service_descriptor_free(lockdownd_service_descriptor_t service)
{
	(void)service;
	return LOCKDOWN_E_SUCCESS;
}
const char *test_lockdownd_strerror(lockdownd_error_t err)
{
	(void)err;
	return "mock";
}

typedef void (*test_fn_t)(void);

static void capture_stderr(test_fn_t fn, char *out, size_t out_len)
{
	FILE *cap = tmpfile();
	assert(cap);
	int saved = dup(STDERR_FILENO);
	assert(saved >= 0 && dup2(fileno(cap), STDERR_FILENO) >= 0);

	fn();

	fflush(stderr);
	rewind(cap);
	memset(out, 0, out_len);
	size_t n = fread(out, 1, out_len - 1, cap);
	out[n] = '\0';

	assert(dup2(saved, STDERR_FILENO) >= 0);
	close(saved);
	fclose(cap);
}

static struct lockdownd_service_descriptor mb2_svc = { 50162, 1, "com.apple.mobilebackup2" };
static struct lockdownd_service_descriptor afc_svc = { 50161, 1, "com.apple.afc" };

static void case_service_connect_refused(void)
{
	mobilebackup2_client_t cli = NULL;
	mock_reset();
	mock.connect_ret = IDEVICE_E_CONNREFUSED;
	assert(mobilebackup2_client_new((idevice_t)&fake_dev, &mb2_svc, &cli) == MOBILEBACKUP2_E_MUX_ERROR);
	assert(cli == NULL && mock.disconnect_calls == 0);
}

static void case_non_mb2_service_quiet(void)
{
	service_client_t svc = NULL;
	mock_reset();
	assert(service_client_new((idevice_t)&fake_dev, &afc_svc, &svc) == SERVICE_E_SUCCESS);
	assert(svc != NULL);
	service_client_free(svc);
}

static void case_tls_error_then_initial_timeout(void)
{
	mobilebackup2_client_t cli = NULL;
	mock_reset();
	mock.ssl_ret = IDEVICE_E_SSL_ERROR;
	mock_push_rx_error(IDEVICE_E_TIMEOUT);
	assert(mobilebackup2_client_new((idevice_t)&fake_dev, &mb2_svc, &cli) == MOBILEBACKUP2_E_RECEIVE_TIMEOUT);
	assert(cli == NULL && mock.ssl_calls == 1 && mock.disconnect_calls == 1);
}

static void case_dl_initial_wrong_message(void)
{
	mobilebackup2_client_t cli = NULL;
	mock_reset();
	plist_t arr = plist_new_array();
	plist_array_append_item(arr, plist_new_string("DLMessageSomethingElse"));
	mock_push_rx_plist(arr);
	plist_free(arr);
	assert(mobilebackup2_client_new((idevice_t)&fake_dev, &mb2_svc, &cli) == MOBILEBACKUP2_E_PLIST_ERROR);
	assert(cli == NULL && mock.disconnect_calls == 1);
}

static void case_dl_bad_version_minor(void)
{
	mobilebackup2_client_t cli = NULL;
	mock_reset();
	mock_push_dl_version(400, 1);
	assert(mobilebackup2_client_new((idevice_t)&fake_dev, &mb2_svc, &cli) == MOBILEBACKUP2_E_BAD_VERSION);
	assert(cli == NULL && mock.disconnect_calls == 1);
}

static void case_dl_bad_version_major(void)
{
	mobilebackup2_client_t cli = NULL;
	mock_reset();
	mock_push_dl_version(500, 0);
	assert(mobilebackup2_client_new((idevice_t)&fake_dev, &mb2_svc, &cli) == MOBILEBACKUP2_E_BAD_VERSION);
	assert(cli == NULL && mock.disconnect_calls == 1);
}

static void case_dl_non_uint_version_no_fake_zero(void)
{
	mobilebackup2_client_t cli = NULL;
	mock_reset();
	plist_t arr = plist_new_array();
	plist_array_append_item(arr, plist_new_string("DLMessageVersionExchange"));
	plist_array_append_item(arr, plist_new_string("400"));
	plist_array_append_item(arr, plist_new_string("0"));
	mock_push_rx_plist(arr);
	plist_free(arr);
	mock_push_rx_error(IDEVICE_E_TIMEOUT);
	assert(mobilebackup2_client_new((idevice_t)&fake_dev, &mb2_svc, &cli) == MOBILEBACKUP2_E_RECEIVE_TIMEOUT);
	assert(cli == NULL && mock.disconnect_calls == 1);
}

static void case_dl_reply_send_failed(void)
{
	mobilebackup2_client_t cli = NULL;
	mock_reset();
	mock_push_dl_version(400, 0);
	mock.send_fail_at_call = 1;
	assert(mobilebackup2_client_new((idevice_t)&fake_dev, &mb2_svc, &cli) == MOBILEBACKUP2_E_MUX_ERROR);
	assert(cli == NULL && mock.disconnect_calls == 1);
}

static void case_dl_ready_timeout(void)
{
	mobilebackup2_client_t cli = NULL;
	mock_reset();
	mock_push_dl_version(400, 0);
	mock_push_rx_error(IDEVICE_E_TIMEOUT);
	assert(mobilebackup2_client_new((idevice_t)&fake_dev, &mb2_svc, &cli) == MOBILEBACKUP2_E_RECEIVE_TIMEOUT);
	assert(cli == NULL && mock.disconnect_calls == 1);
}

static void case_dl_ready_wrong_message(void)
{
	mobilebackup2_client_t cli = NULL;
	mock_reset();
	mock_push_dl_version(400, 0);
	plist_t arr = plist_new_array();
	plist_array_append_item(arr, plist_new_string("DLMessageNotReady"));
	mock_push_rx_plist(arr);
	plist_free(arr);
	assert(mobilebackup2_client_new((idevice_t)&fake_dev, &mb2_svc, &cli) == MOBILEBACKUP2_E_PLIST_ERROR);
	assert(cli == NULL && mock.disconnect_calls == 1);
}

static void case_hello_send_fail_no_double_free(void)
{
	mobilebackup2_client_t cli = NULL;
	mock_reset();
	mock_push_dl_version(400, 0);
	mock_push_dl_ready();
	assert(mobilebackup2_client_new((idevice_t)&fake_dev, &mb2_svc, &cli) == MOBILEBACKUP2_E_SUCCESS);
	assert(cli != NULL);
	/* Fail the very next send (Hello length header). Exercises mobilebackup2-hello-cleanup.patch. */
	mock.send_fail_at_call = mock.send_calls + 1;
	double vers[2] = { 2.0, 2.1 };
	double rem = 0.0;
	assert(mobilebackup2_version_exchange(cli, vers, 2, &rem) == MOBILEBACKUP2_E_MUX_ERROR);
	mobilebackup2_client_free(cli);
	assert(mock.disconnect_calls == 1);
}

static void case_hello_no_common_version(void)
{
	mobilebackup2_client_t cli = NULL;
	mock_reset();
	mock_push_dl_version(400, 0);
	mock_push_dl_ready();
	mock_push_mb2_response(1, 0, 0.0);
	assert(mobilebackup2_client_new((idevice_t)&fake_dev, &mb2_svc, &cli) == MOBILEBACKUP2_E_SUCCESS);
	double vers[2] = { 2.0, 2.1 };
	double rem = 0.0;
	assert(mobilebackup2_version_exchange(cli, vers, 2, &rem) == MOBILEBACKUP2_E_NO_COMMON_VERSION);
	mobilebackup2_client_free(cli);
}

static void case_hello_missing_proto_ver(void)
{
	mobilebackup2_client_t cli = NULL;
	mock_reset();
	mock_push_dl_version(400, 0);
	mock_push_dl_ready();
	mock_push_mb2_response(0, 0, 0.0);
	assert(mobilebackup2_client_new((idevice_t)&fake_dev, &mb2_svc, &cli) == MOBILEBACKUP2_E_SUCCESS);
	double vers[2] = { 2.0, 2.1 };
	double rem = 0.0;
	assert(mobilebackup2_version_exchange(cli, vers, 2, &rem) == MOBILEBACKUP2_E_PLIST_ERROR);
	mobilebackup2_client_free(cli);
}

static void case_full_handshake_success(void)
{
	mobilebackup2_client_t cli = NULL;
	mock_reset();
	mock_push_dl_version(400, 0);
	mock_push_dl_ready();
	mock_push_mb2_response(0, 1, 2.1);
	assert(mobilebackup2_client_new((idevice_t)&fake_dev, &mb2_svc, &cli) == MOBILEBACKUP2_E_SUCCESS);
	double vers[2] = { 2.0, 2.1 };
	double rem = 0.0;
	assert(mobilebackup2_version_exchange(cli, vers, 2, &rem) == MOBILEBACKUP2_E_SUCCESS);
	assert(rem == 2.1);
	mobilebackup2_client_free(cli);
}

int main(void)
{
	char out[8192];

	/* 1. Disabled by default: zero IOSBK_BACKUP_DIAG lines. */
	unsetenv("IOSBK_BACKUP_DIAG");
	capture_stderr(case_full_handshake_success, out, sizeof(out));
	assert(strstr(out, "IOSBK_BACKUP_DIAG") == NULL);

	assert(setenv("IOSBK_BACKUP_DIAG", "1", 1) == 0);

	/* 2. service_connect preserves raw IDEVICE_E_CONNREFUSED (-5). */
	capture_stderr(case_service_connect_refused, out, sizeof(out));
	assert(strstr(out, "stage=service_connect domain=idevice result=begin code=0 ssl_requested=1") != NULL);
	assert(strstr(out, "stage=service_connect domain=idevice result=error code=-5 ssl_requested=1") != NULL);

	/* 3. Non-mobilebackup2 service emits no service_* diagnostics. */
	capture_stderr(case_non_mb2_service_quiet, out, sizeof(out));
	assert(strstr(out, "IOSBK_BACKUP_DIAG") == NULL);

	/* 4. SSL failure is recorded while preserving current non-fail-fast baseline, followed by DL timeout. */
	capture_stderr(case_tls_error_then_initial_timeout, out, sizeof(out));
	assert(strstr(out, "stage=service_tls domain=service result=error code=-4 ssl_requested=1") != NULL);
	assert(strstr(out, "stage=device_link_initial_receive domain=dl result=error code=-5") != NULL);

	/* 5. DL wrong initial message -> plist error (-2). */
	capture_stderr(case_dl_initial_wrong_message, out, sizeof(out));
	assert(strstr(out, "stage=device_link_initial_receive domain=dl result=error code=-2") != NULL);

	/* 6. DL version > 400.0 (both minor and major) reports actual remote version & code -6. */
	capture_stderr(case_dl_bad_version_minor, out, sizeof(out));
	assert(strstr(out, "stage=device_link_version domain=dl result=error code=-6 dl_major=400 dl_minor=1") != NULL);

	capture_stderr(case_dl_bad_version_major, out, sizeof(out));
	assert(strstr(out, "stage=device_link_version domain=dl result=error code=-6 dl_major=500 dl_minor=0") != NULL);

	/* 7. Non-UINT version node reports -2 without fabricating dl_major=0 dl_minor=0. */
	capture_stderr(case_dl_non_uint_version_no_fake_zero, out, sizeof(out));
	assert(strstr(out, "stage=device_link_version domain=dl result=error code=-2 elapsed_ms=") != NULL);
	assert(strstr(out, "dl_major=") == NULL);

	/* 8. DLVersionsOk send error. */
	capture_stderr(case_dl_reply_send_failed, out, sizeof(out));
	assert(strstr(out, "stage=device_link_reply_send domain=dl result=error code=-3") != NULL);

	/* 9. DeviceReady timeout and wrong message. */
	capture_stderr(case_dl_ready_timeout, out, sizeof(out));
	assert(strstr(out, "stage=device_link_ready_receive domain=dl result=error code=-5") != NULL);

	capture_stderr(case_dl_ready_wrong_message, out, sizeof(out));
	assert(strstr(out, "stage=device_link_ready_receive domain=dl result=error code=-2") != NULL);

	/* 10. Hello send failure does not double-free dict and emits hello_send error. */
	capture_stderr(case_hello_send_fail_no_double_free, out, sizeof(out));
	assert(strstr(out, "stage=mobilebackup2_hello_send domain=mb2 result=error code=-3") != NULL);

	/* 11. Hello ErrorCode=1 -> -8, missing ProtocolVersion -> -2. */
	capture_stderr(case_hello_no_common_version, out, sizeof(out));
	assert(strstr(out, "stage=mobilebackup2_hello_receive domain=mb2 result=error code=-8") != NULL);

	capture_stderr(case_hello_missing_proto_ver, out, sizeof(out));
	assert(strstr(out, "stage=mobilebackup2_hello_receive domain=mb2 result=error code=-2") != NULL);

	/* 12. Full handshake success emits ok for every stage. */
	capture_stderr(case_full_handshake_success, out, sizeof(out));
	assert(strstr(out, "stage=service_connect domain=idevice result=ok code=0 ssl_requested=1") != NULL);
	assert(strstr(out, "stage=service_tls domain=service result=ok code=0 ssl_requested=1") != NULL);
	assert(strstr(out, "stage=device_link_initial_receive domain=dl result=ok code=0") != NULL);
	assert(strstr(out, "stage=device_link_version domain=dl result=ok code=0 dl_major=400 dl_minor=0") != NULL);
	assert(strstr(out, "stage=device_link_reply_send domain=dl result=ok code=0") != NULL);
	assert(strstr(out, "stage=device_link_ready_receive domain=dl result=ok code=0") != NULL);
	assert(strstr(out, "stage=mobilebackup2_hello_send domain=mb2 result=ok code=0") != NULL);
	assert(strstr(out, "stage=mobilebackup2_hello_receive domain=mb2 result=ok code=0") != NULL);

	mock_reset();
	unsetenv("IOSBK_BACKUP_DIAG");
	puts("backup handshake library tests passed");
	return 0;
}
