package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// 每个谷歌账号的浏览器指纹保存在 <数据目录>/fingerprints 下，文件名与格式和 AIStudio2API 的
// camoufox-fingerprint.json 相同，这样一个谷歌账号在两个服务里可以用同一套指纹：
//
//	ais/<AIStudio2API 的账号名>/camoufox-fingerprint.json  由 dayie-identity-sync.timer 从 AIStudio2API 复制来
//	accounts/<账号 ID>/camoufox-fingerprint.json            这个账号上一次授权时实际用的指纹
//	accounts/<账号 ID>/source.json                          这份指纹的来源
//	work/<授权会话 ID>/                                      授权进行期间浏览器使用的工作目录
//
// 账号的 Google 登录状态（Cookie 与网页本地存储，即 AIStudio2API 账号目录里的 storage-state.json）保存在
// <数据目录>/logins 下，同样由 dayie-identity-sync.timer 从 AIStudio2API 复制来，只用来在服务器浏览器里授权时
// 省掉重新登录：
//
//	ais/<AIStudio2API 的账号名>/storage-state.json  登录状态
//	ais/<AIStudio2API 的账号名>/source.json          这个账号在 AIStudio2API 里单独设置的出口（密码打码，只用于提示）
const (
	fingerprintFileName = "camoufox-fingerprint.json"
	fingerprintMaxBytes = 8 << 20
	loginStateFileName  = "storage-state.json"
	loginSourceFileName = "source.json"
	loginStateMaxBytes  = 16 << 20
)

// fingerprintNamePattern 限定 AIStudio2API 账号名（通常是小写邮箱）与 Robin 账号 ID 在路径中的写法
var fingerprintNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@+-]{0,127}$`)

// validFingerprintName 报告一个名字能否直接用作目录名：不含路径分隔符，也不是 "."、".." 或以点开头的名字
func validFingerprintName(name string) bool {
	return fingerprintNamePattern.MatchString(name)
}

var errFingerprintUnknown = errors.New("没有找到这份指纹")

// fingerprintSource 说明一次授权使用哪一份指纹：AIStudio2API 为同一个谷歌账号保存的那一份，或为这个账号新建
type fingerprintSource struct {
	Source string `json:"source"` // "account" | "ais" | "new"
	Name   string `json:"name,omitempty"`
}

// aisFingerprint 列出一份可以选用的 AIStudio2API 指纹；UsedBy 是这里已经用它授权过的账号 ID
type aisFingerprint struct {
	Name   string `json:"name"`
	UsedBy string `json:"used_by,omitempty"`
	// LoginState 说明这个账号在 AIStudio2API 里的登录状态也已同步过来，授权时可以直接带上
	LoginState bool `json:"login_state"`
	// LoginExit 是这个账号在 AIStudio2API 里单独设置的出口（密码打码），为空表示那里没有单独设置
	LoginExit string `json:"login_exit,omitempty"`
}

// fingerprintStore 管理数据目录下的 fingerprints 与 logins 目录
type fingerprintStore struct {
	root      string
	loginRoot string
}

func newFingerprintStore(dataDir string) *fingerprintStore {
	return &fingerprintStore{
		root:      filepath.Join(dataDir, "fingerprints"),
		loginRoot: filepath.Join(dataDir, "logins"),
	}
}

// validFingerprintFile 报告 path 是否是一份完整可读的指纹文件
func validFingerprintFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.Size() <= 0 || info.Size() > fingerprintMaxBytes {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var config map[string]any
	return json.Unmarshal(data, &config) == nil
}

// readFingerprint 读取并校验一份指纹文件
func readFingerprint(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errFingerprintUnknown
		}
		return nil, fmt.Errorf("读取指纹文件: %w", err)
	}
	if len(data) == 0 || len(data) > fingerprintMaxBytes {
		return nil, fmt.Errorf("指纹文件大小不对（%d 字节）", len(data))
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil || config == nil {
		return nil, fmt.Errorf("指纹文件不是一份完整的 JSON")
	}
	return data, nil
}

// writePrivateFile 以仅属主可读的权限原子写入一个文件（先写临时文件再改名）
func writePrivateFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("创建指纹目录: %w", err)
	}
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return fmt.Errorf("写入指纹文件: %w", err)
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return fmt.Errorf("保存指纹文件: %w", err)
	}
	return nil
}

// sources 返回每个账号的指纹来源：账号 ID → 来源
func (f *fingerprintStore) sources() map[string]fingerprintSource {
	result := make(map[string]fingerprintSource)
	entries, err := os.ReadDir(filepath.Join(f.root, "accounts"))
	if err != nil {
		return result
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(f.root, "accounts", entry.Name(), "source.json"))
		if err != nil {
			continue
		}
		var source fingerprintSource
		if json.Unmarshal(data, &source) == nil {
			result[entry.Name()] = source
		}
	}
	return result
}

// listAIS 列出已从 AIStudio2API 复制来、可以选用的指纹；读不懂的条目不列出
func (f *fingerprintStore) listAIS() []aisFingerprint {
	entries, err := os.ReadDir(filepath.Join(f.root, "ais"))
	if err != nil {
		return nil
	}
	usedBy := make(map[string]string)
	for accountID, source := range f.sources() {
		if source.Source == "ais" && source.Name != "" {
			usedBy[source.Name] = accountID
		}
	}
	var result []aisFingerprint
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || !validFingerprintName(entry.Name()) {
			continue
		}
		if !validFingerprintFile(filepath.Join(f.root, "ais", entry.Name(), fingerprintFileName)) {
			continue
		}
		login, exit := f.loginState(entry.Name())
		result = append(result, aisFingerprint{Name: entry.Name(), UsedBy: usedBy[entry.Name()], LoginState: login, LoginExit: exit})
	}
	return result
}

// validLoginStateFile 报告 path 是否是一份完整可读的登录状态
func validLoginStateFile(path string) bool {
	_, err := readLoginState(path)
	return err == nil
}

var errLoginStateUnknown = errors.New("没有可用的登录状态")

// readLoginState 读取并校验一份登录状态：是一个普通文件，大小在限内，内容是一个 JSON 对象。校验的是读到的
// 字节本身，调用方之后使用的也正是这些字节，所以文件在列出之后被换掉或写坏时，坏内容不会交到浏览器手里。
// 没有这样的文件时返回 errLoginStateUnknown。
func readLoginState(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errLoginStateUnknown
		}
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > loginStateMaxBytes {
		return nil, errLoginStateUnknown
	}
	data, err := io.ReadAll(io.LimitReader(file, loginStateMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > loginStateMaxBytes || !loginStateObject(data) {
		return nil, errLoginStateUnknown
	}
	return data, nil
}

// loginStateObject 报告 data 是否是一个 JSON 对象（Playwright storage state 的外形）
func loginStateObject(data []byte) bool {
	var state map[string]any
	return json.Unmarshal(data, &state) == nil && state != nil
}

// loginState 报告 AIStudio2API 账号 name 的登录状态是否可用，以及它在 AIStudio2API 里单独设置的出口
func (f *fingerprintStore) loginState(name string) (bool, string) {
	if !validFingerprintName(name) || !validLoginStateFile(filepath.Join(f.loginRoot, "ais", name, loginStateFileName)) {
		return false, ""
	}
	data, err := os.ReadFile(filepath.Join(f.loginRoot, "ais", name, loginSourceFileName))
	if err != nil {
		return true, ""
	}
	var source struct {
		Proxy string `json:"proxy"`
	}
	_ = json.Unmarshal(data, &source)
	return true, source.Proxy
}

// prepareLogin 把 AIStudio2API 账号 name 的登录状态复制进授权工作目录，浏览器启动时从那里读取；授权结束后
// 工作目录连同这份副本一起删除。没有可用的登录状态时返回 false，授权照常进行（需要登录）。
func (f *fingerprintStore) prepareLogin(flowID, name string) (bool, error) {
	if !validFingerprintName(name) {
		return false, nil
	}
	data, err := readLoginState(filepath.Join(f.loginRoot, "ais", name, loginStateFileName))
	if errors.Is(err, errLoginStateUnknown) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("读取 AIStudio2API 的登录状态: %w", err)
	}
	if err := writePrivateFile(filepath.Join(f.workDir(flowID), loginStateFileName), data); err != nil {
		return false, fmt.Errorf("准备登录状态: %w", err)
	}
	return true, nil
}

// hasAccount 报告账号是否保存过自己的指纹
func (f *fingerprintStore) hasAccount(accountID string) bool {
	return validFingerprintName(accountID) &&
		validFingerprintFile(filepath.Join(f.root, "accounts", accountID, fingerprintFileName))
}

// usable 报告这个指纹来源现在能否用于 accountID 这个账号
func (f *fingerprintStore) usable(source fingerprintSource, accountID string) bool {
	switch source.Source {
	case "", "new":
		return true
	case "account":
		return accountID != "" && f.hasAccount(accountID)
	case "ais":
		return validFingerprintName(source.Name) &&
			validFingerprintFile(filepath.Join(f.root, "ais", source.Name, fingerprintFileName))
	}
	return false
}

// workDir 返回一次授权的工作目录
func (f *fingerprintStore) workDir(flowID string) string {
	return filepath.Join(f.root, "work", flowID)
}

// removeWork 删除一次授权的工作目录
func (f *fingerprintStore) removeWork(flowID string) {
	_ = os.RemoveAll(filepath.Join(f.root, "work", flowID))
}

// removeStaleWork 删除全部工作目录：服务启动时没有进行中的授权，留在磁盘上的都是上一次运行遗留的
func (f *fingerprintStore) removeStaleWork() {
	_ = os.RemoveAll(filepath.Join(f.root, "work"))
}

// prepare 把选定的指纹复制进工作目录；来源是 "new" 时目录留空，由浏览器组件生成并保存第一份指纹
func (f *fingerprintStore) prepare(flowID string, source fingerprintSource, accountID string) error {
	work := f.workDir(flowID)
	if err := os.MkdirAll(work, 0o700); err != nil {
		return fmt.Errorf("创建授权工作目录: %w", err)
	}
	_ = os.RemoveAll(filepath.Join(work, fingerprintFileName))
	switch source.Source {
	case "new", "":
		return nil
	case "account":
		if !validFingerprintName(accountID) {
			return errFingerprintUnknown
		}
		return f.copyInto(work, filepath.Join(f.root, "accounts", accountID, fingerprintFileName))
	case "ais":
		if !validFingerprintName(source.Name) {
			return errFingerprintUnknown
		}
		return f.copyInto(work, filepath.Join(f.root, "ais", source.Name, fingerprintFileName))
	default:
		return fmt.Errorf("未知的指纹来源：%q", source.Source)
	}
}

func (f *fingerprintStore) copyInto(work, origin string) error {
	data, err := readFingerprint(origin)
	if err != nil {
		if errors.Is(err, errFingerprintUnknown) {
			return errFingerprintUnknown
		}
		return fmt.Errorf("%s 里的指纹：%w", filepath.Base(filepath.Dir(origin)), err)
	}
	return writePrivateFile(filepath.Join(work, fingerprintFileName), data)
}

// promote 在授权成功后把这次实际使用的指纹保存为该账号的指纹
func (f *fingerprintStore) promote(flowID, accountID string, source fingerprintSource) error {
	if !validFingerprintName(accountID) {
		return fmt.Errorf("账号 ID 不能用作目录名")
	}
	data, err := readFingerprint(filepath.Join(f.workDir(flowID), fingerprintFileName))
	if err != nil {
		return err
	}
	target := filepath.Join(f.root, "accounts", accountID)
	if err := writePrivateFile(filepath.Join(target, fingerprintFileName), data); err != nil {
		return err
	}
	// Re-authorising with "this account's previous fingerprint" keeps the note of where that fingerprint came
	// from (for example the AIStudio2API account it belongs to), so it is still listed as in use.
	previous, _ := os.ReadFile(filepath.Join(target, "source.json"))
	if source.Source != "account" || len(previous) == 0 {
		encoded, _ := json.Marshal(source)
		if err := writeFileAtomic(filepath.Join(target, "source.json"), append(encoded, '\n')); err != nil {
			return fmt.Errorf("保存指纹来源: %w", err)
		}
	}
	return nil
}

// removeAccount 删除一个账号保存的指纹；账号本身从 Robin2API 移除时调用
func (f *fingerprintStore) removeAccount(accountID string) {
	if validFingerprintName(accountID) {
		_ = os.RemoveAll(filepath.Join(f.root, "accounts", accountID))
	}
}

// writeFileAtomic 先写临时文件再改名，读到的要么是旧内容要么是完整的新内容
func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
