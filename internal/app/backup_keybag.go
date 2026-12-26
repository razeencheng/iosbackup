package app

import (
	"context"

	"iosbackup/internal/ioscrypto"
)

// 只识别有界的备份密钥包格式。未知字段/重复标签/截断不推断等价，
// 不能因宽松解析而把不同密码或不同类别的包装密钥归入同一保留代。
// 严格模式与只读解密容忍模式在 internal/ioscrypto 中完全隔离；
// 此处始终调用严格模式以 100% 保留 sameHistoryEncryption 的 fail-closed 语义。
type backupKeybag struct {
	header map[string][]byte
	keys   []map[string][]byte
}

func parseBackupKeybag(data []byte) (backupKeybag, bool) {
	strict, err := ioscrypto.ParseStrictKeybag(data)
	if err != nil {
		return backupKeybag{}, false
	}
	return backupKeybag{header: strict.Header, keys: strict.Keys}, true
}

// 仅规范化字段与完整类别组的顺序，类别与密钥始终成组，所有字节均参与摘要。
func (b backupKeybag) identity() [32]byte {
	return (&ioscrypto.StrictKeybag{Header: b.header, Keys: b.keys}).Identity()
}

// 此校验只证明给定密码能解开包装密钥，不读取清单/文件，不标记真机恢复已验证。
// 密钥派生在应用及代际锁外执行；迭代次数有上限，每 16,384 轮检查上下文取消。
func backupKeybagPasswordMatches(ctx context.Context, data []byte, password string) bool {
	if password == "" {
		return false
	}
	pw := []byte(password)
	defer clear(pw)
	return ioscrypto.VerifyStrictKeybagPassword(ctx, data, pw) == nil
}

// RFC 3394 §2.2.2 / §2.2.3.1。只返回完整性结论，不将解包后的密钥交给调用方。
func backupWrappedKeyMatches(key, wrapped []byte) bool {
	unwrapped, err := ioscrypto.UnwrapKey32(key, wrapped)
	clear(unwrapped[:])
	return err == nil
}
