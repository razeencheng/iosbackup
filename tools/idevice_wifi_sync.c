#define _POSIX_C_SOURCE 200809L

/* idevice_wifi_sync [-u UDID] on|off|status
 * 切换「通过 Wi-Fi 与此 iPhone 同步」（lockdown domain com.apple.mobile.wireless_lockdown
 * 的 EnableWifiConnections 键）。必须在设备已连接且已配对时运行。
 * 支持 -u 与 idevice* 工具一致，便于调用方统一注入 UDID。
 * 参考 JerryGHT04/ios-backup-station 的 wifi_sync.c；本项目按 AGPL-3.0-only 发布。 */
#include <stdio.h>
#include <string.h>
#include <stdint.h>
#include <unistd.h>
#include <libimobiledevice/libimobiledevice.h>
#include <libimobiledevice/lockdown.h>
#include <plist/plist.h>

#define DOMAIN "com.apple.mobile.wireless_lockdown"
#define KEY "EnableWifiConnections"

int main(int argc, char **argv) {
    const char *udid = NULL;
    int opt;
    while ((opt = getopt(argc, argv, "+u:")) != -1) {
        switch (opt) {
        case 'u':
            udid = optarg;
            break;
        default:
            fprintf(stderr, "usage: %s [-u UDID] on|off|status\n", argv[0]);
            return 2;
        }
    }
    if (optind >= argc) {
        fprintf(stderr, "usage: %s [-u UDID] on|off|status\n", argv[0]);
        return 2;
    }
    const char *action = argv[optind];
    int want_off = strcmp(action, "off") == 0;
    int want_on = strcmp(action, "on") == 0;
    if (!want_on && !want_off && strcmp(action, "status") != 0) {
        fprintf(stderr, "ERROR: action must be on|off|status, got %s\n", action);
        return 2;
    }

    idevice_t dev = NULL;
    if (idevice_new_with_options(&dev, udid, IDEVICE_LOOKUP_USBMUX) != IDEVICE_E_SUCCESS) {
        fprintf(stderr, "ERROR: device not found over USB\n");
        return 1;
    }
    lockdownd_client_t c = NULL;
    lockdownd_error_t le = lockdownd_client_new_with_handshake(dev, &c, "wifi-sync");
    if (le != LOCKDOWN_E_SUCCESS) {
        fprintf(stderr, "ERROR: lockdown handshake failed (%d). Is the phone unlocked and paired?\n", le);
        idevice_free(dev);
        return 1;
    }
    int rc = 0;
    if (want_on || want_off) {
        plist_t v = plist_new_bool(want_on);
        le = lockdownd_set_value(c, DOMAIN, KEY, v);
        /* v 所有权已随请求转移；此处 free 会 double free。 */
        if (le != LOCKDOWN_E_SUCCESS) {
            fprintf(stderr, "ERROR: set_value failed (%d)\n", le);
            rc = 1;
        }
    }
    plist_t cur = NULL;
    if (lockdownd_get_value(c, DOMAIN, KEY, &cur) == LOCKDOWN_E_SUCCESS && cur) {
        uint8_t b = 0;
        if (plist_get_node_type(cur) == PLIST_BOOLEAN) plist_get_bool_val(cur, &b);
        printf("%s=%s\n", KEY, b ? "true" : "false");
        plist_free(cur);
    } else {
        printf("%s=unset\n", KEY);
    }
    lockdownd_client_free(c);
    idevice_free(dev);
    return rc;
}
