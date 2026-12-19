#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#ifdef NDEBUG
#error "usbmuxd_conf_test must not be compiled with NDEBUG"
#endif
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/resource.h>
#include <sys/stat.h>
#include <sys/wait.h>
#include <unistd.h>

#include <plist/plist.h>

#include "conf.h"
#include "log.h"

/* Always evaluate condition regardless of NDEBUG and abort with exact location on failure. */
#define CHECK(cond)                                                                           \
	do {                                                                                  \
		if (!(cond)) {                                                                \
			fprintf(stderr, "CHECK failed at %s:%d: %s\n", __FILE__, __LINE__,    \
			        #cond);                                                       \
			abort();                                                              \
		}                                                                             \
	} while (0)

/* Satisfy log.c reference to main.c global when linking conf.c standalone. */
int use_logfile = 0;

static char *make_sample_record(const char *host_id, uint32_t *out_len)
{
	plist_t dict = plist_new_dict();
	CHECK(dict != NULL);
	plist_dict_set_item(dict, "HostID", plist_new_string(host_id));
	plist_dict_set_item(dict, "SystemBUID", plist_new_string("11111111-2222-3333-4444-555555555555"));
	plist_dict_set_item(dict, "HostCertificate", plist_new_data("dummy-cert-payload-0123456789", 29));

	char *xml = NULL;
	uint32_t len = 0;
	CHECK(plist_to_xml(dict, &xml, &len) == PLIST_ERR_SUCCESS);
	plist_free(dict);
	CHECK(xml != NULL && len > 32);
	*out_len = len;
	return xml;
}

static int count_tmp_entries(const char *dir_path)
{
	DIR *d = opendir(dir_path);
	CHECK(d != NULL);
	int count = 0;
	struct dirent *ent;
	while ((ent = readdir(d)) != NULL) {
		if (strstr(ent->d_name, ".tmp.") != NULL) {
			count++;
		}
	}
	closedir(d);
	return count;
}

static int count_plist_entries(const char *dir_path)
{
	DIR *d = opendir(dir_path);
	CHECK(d != NULL);
	int count = 0;
	struct dirent *ent;
	while ((ent = readdir(d)) != NULL) {
		size_t n = strlen(ent->d_name);
		if (n > 6 && strcmp(ent->d_name + n - 6, ".plist") == 0) {
			count++;
		}
	}
	closedir(d);
	return count;
}

static void assert_file_mode_and_contains(const char *path, mode_t want_mode, const char *needle)
{
	struct stat st;
	CHECK(lstat(path, &st) == 0);
	CHECK(S_ISREG(st.st_mode));
	CHECK((st.st_mode & 07777) == want_mode);

	int fd = open(path, O_RDONLY);
	CHECK(fd >= 0);
	char buf[8192];
	ssize_t n = read(fd, buf, sizeof(buf) - 1);
	close(fd);
	CHECK(n > 0);
	buf[n] = '\0';
	CHECK(strstr(buf, "<?xml") != NULL);
	CHECK(strstr(buf, needle) != NULL);
}

static void run_midwrite_failure_child(const char *dir_path, const char *udid, const char *rec_path, ino_t orig_ino)
{
	pid_t pid = fork();
	CHECK(pid >= 0);
	if (pid == 0) {
		/* Force write() to fail mid-write with EFBIG even when running as root. */
		signal(SIGXFSZ, SIG_IGN);
		struct rlimit rl;
		rl.rlim_cur = 16;
		rl.rlim_max = 16;
		CHECK(setrlimit(RLIMIT_FSIZE, &rl) == 0);

		CHECK(config_set_config_dir(dir_path) == 0);
		uint32_t len = 0;
		char *new_xml = make_sample_record("HOST-SHOULD-FAIL", &len);
		int rc = config_set_device_record(udid, new_xml, len);
		plist_mem_free(new_xml);
		CHECK(rc < 0);
		_exit(0);
	}
	int status = 0;
	CHECK(waitpid(pid, &status, 0) == pid);
	CHECK(WIFEXITED(status) && WEXITSTATUS(status) == 0);

	/* Original valid pairing record & inode must be preserved with zero leftover temp files. */
	struct stat st;
	CHECK(lstat(rec_path, &st) == 0);
	CHECK(st.st_ino == orig_ino);
	assert_file_mode_and_contains(rec_path, 0600, "HOST-V2");
	CHECK(count_tmp_entries(dir_path) == 0);
	CHECK(count_plist_entries(dir_path) == 1);
}

static void run_readonly_dir_failure_child(const char *dir_path, const char *udid, const char *rec_path, ino_t orig_ino)
{
	if (geteuid() != 0) {
		return;
	}
	/* Own the temp directory as nobody (65534) and drop privileges so 0500 enforces EACCES. */
	CHECK(chown(dir_path, 65534, 65534) == 0);
	CHECK(chown(rec_path, 65534, 65534) == 0);
	CHECK(chmod(dir_path, 0500) == 0);

	pid_t pid = fork();
	CHECK(pid >= 0);
	if (pid == 0) {
		CHECK(setgid(65534) == 0);
		CHECK(setuid(65534) == 0);
		CHECK(config_set_config_dir(dir_path) == 0);
		uint32_t len = 0;
		char *new_xml = make_sample_record("HOST-RO-FAIL", &len);
		int rc = config_set_device_record(udid, new_xml, len);
		plist_mem_free(new_xml);
		CHECK(rc == -EACCES);
		_exit(0);
	}
	int status = 0;
	CHECK(waitpid(pid, &status, 0) == pid);
	CHECK(chmod(dir_path, 0700) == 0);
	CHECK(WIFEXITED(status) && WEXITSTATUS(status) == 0);

	struct stat st;
	CHECK(lstat(rec_path, &st) == 0);
	CHECK(st.st_ino == orig_ino);
	assert_file_mode_and_contains(rec_path, 0600, "HOST-V2");
	CHECK(count_tmp_entries(dir_path) == 0);
}

int main(void)
{
	/* Intentionally relax umask to 0022 to prove 0600 is enforced explicitly on open + fchmod. */
	umask(0022);
	log_level = LL_WARNING;

	char tpl[] = "/tmp/usbmuxd-conf-test-XXXXXX";
	char *base = mkdtemp(tpl);
	CHECK(base != NULL);

	/* 1. Verify 0700 directory mode is preserved and new record is written as 0600 XML plist. */
	char dir700[512];
	snprintf(dir700, sizeof(dir700), "%s/lockdown-700", base);
	CHECK(mkdir(dir700, 0700) == 0);
	CHECK(chmod(dir700, 0700) == 0);
	CHECK(config_set_config_dir(dir700) == 0);

	const char *udid = "TEST-UDID-001";
	uint32_t len1 = 0;
	char *xml1 = make_sample_record("HOST-V1", &len1);
	CHECK(config_set_device_record(udid, xml1, len1) == 0);
	plist_mem_free(xml1);

	char rec_path[600];
	snprintf(rec_path, sizeof(rec_path), "%s/%s.plist", dir700, udid);
	assert_file_mode_and_contains(rec_path, 0600, "HOST-V1");
	CHECK(count_tmp_entries(dir700) == 0);
	CHECK(count_plist_entries(dir700) == 1);

	struct stat dir_st;
	CHECK(lstat(dir700, &dir_st) == 0);
	CHECK((dir_st.st_mode & 07777) == 0700);

	/* 2. Atomic update replaces content while keeping 0600 and zero temp files. */
	uint32_t len2 = 0;
	char *xml2 = make_sample_record("HOST-V2", &len2);
	CHECK(config_set_device_record(udid, xml2, len2) == 0);
	plist_mem_free(xml2);
	assert_file_mode_and_contains(rec_path, 0600, "HOST-V2");
	CHECK(count_tmp_entries(dir700) == 0);

	struct stat rec_st;
	CHECK(lstat(rec_path, &rec_st) == 0);
	ino_t v2_ino = rec_st.st_ino;

	/* 3. Mid-write failure (EFBIG) and read-only directory failure (EACCES) both preserve V2 intact. */
	run_midwrite_failure_child(dir700, udid, rec_path, v2_ino);
	run_readonly_dir_failure_child(dir700, udid, rec_path, v2_ino);

	/* 4. SystemConfiguration.plist (SystemBUID) also uses atomic 0600 write. */
	char *buid = NULL;
	config_get_system_buid(&buid);
	CHECK(buid != NULL && strlen(buid) == 36);
	char sys_path[600];
	snprintf(sys_path, sizeof(sys_path), "%s/SystemConfiguration.plist", dir700);
	assert_file_mode_and_contains(sys_path, 0600, buid);
	free(buid);
	CHECK(count_tmp_entries(dir700) == 0);

	/* 5. Startup cleanup removes stale .*.plist.tmp.* regular files without touching real records or symlinks. */
	char stale_tmp[600];
	snprintf(stale_tmp, sizeof(stale_tmp), "%s/.%s.plist.tmp.abc123", dir700, udid);
	int tfd = open(stale_tmp, O_WRONLY | O_CREAT | O_EXCL, 0600);
	CHECK(tfd >= 0);
	close(tfd);
	char stale_link[600];
	snprintf(stale_link, sizeof(stale_link), "%s/.LINK.plist.tmp.zzz999", dir700);
	CHECK(symlink(rec_path, stale_link) == 0);

	config_cleanup_temp_files();
	CHECK(lstat(stale_tmp, &rec_st) == -1 && errno == ENOENT);
	CHECK(lstat(stale_link, &rec_st) == 0 && S_ISLNK(rec_st.st_mode));
	CHECK(unlink(stale_link) == 0);
	assert_file_mode_and_contains(rec_path, 0600, "HOST-V2");

	/* 6. Verify 0755 directory mode (compose default) is also preserved untouched. */
	char dir755[512];
	snprintf(dir755, sizeof(dir755), "%s/lockdown-755", base);
	CHECK(mkdir(dir755, 0755) == 0);
	CHECK(chmod(dir755, 0755) == 0);
	CHECK(config_set_config_dir(dir755) == 0);
	uint32_t len3 = 0;
	char *xml3 = make_sample_record("HOST-755", &len3);
	CHECK(config_set_device_record(udid, xml3, len3) == 0);
	plist_mem_free(xml3);
	CHECK(lstat(dir755, &dir_st) == 0);
	CHECK((dir_st.st_mode & 07777) == 0755);

	/* 7. Symlink target is atomically replaced without modifying the external symlink target file. */
	char canary[600];
	snprintf(canary, sizeof(canary), "%s/canary.txt", base);
	int cfd = open(canary, O_WRONLY | O_CREAT | O_EXCL, 0600);
	CHECK(cfd >= 0);
	CHECK(write(cfd, "CANARY-INTACT", 13) == 13);
	close(cfd);

	const char *sym_udid = "TEST-SYMLINK-TARGET";
	char sym_rec[600];
	snprintf(sym_rec, sizeof(sym_rec), "%s/%s.plist", dir700, sym_udid);
	CHECK(config_set_config_dir(dir700) == 0);
	CHECK(symlink(canary, sym_rec) == 0);
	uint32_t len4 = 0;
	char *xml4 = make_sample_record("HOST-REPLACED-SYMLINK", &len4);
	CHECK(config_set_device_record(sym_udid, xml4, len4) == 0);
	plist_mem_free(xml4);
	assert_file_mode_and_contains(sym_rec, 0600, "HOST-REPLACED-SYMLINK");
	int cfd2 = open(canary, O_RDONLY);
	CHECK(cfd2 >= 0);
	char cbuf[32];
	ssize_t cn = read(cfd2, cbuf, sizeof(cbuf) - 1);
	close(cfd2);
	CHECK(cn == 13);
	cbuf[cn] = '\0';
	CHECK(strcmp(cbuf, "CANARY-INTACT") == 0);

	/* 8. Rename failure (target path is an existing directory) returns error and leaves zero temp files. */
	const char *dir_udid = "TEST-RENAME-EISDIR";
	char dir_target[600];
	snprintf(dir_target, sizeof(dir_target), "%s/%s.plist", dir700, dir_udid);
	CHECK(mkdir(dir_target, 0700) == 0);
	uint32_t len5 = 0;
	char *xml5 = make_sample_record("HOST-EISDIR", &len5);
	int rc_eisdir = config_set_device_record(dir_udid, xml5, len5);
	plist_mem_free(xml5);
	CHECK(rc_eisdir < 0);
	CHECK(count_tmp_entries(dir700) == 0);
	struct stat dt_st;
	CHECK(lstat(dir_target, &dt_st) == 0 && S_ISDIR(dt_st.st_mode));

	printf("usbmuxd_conf_test: all 8 assertions passed\n");
	return 0;
}
