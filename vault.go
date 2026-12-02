package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const (
	vaultMagic      = "GDPV1"
	vaultVersion    = 1
	vaultIterations = 600000
	vaultSaltLen    = 16
	vaultKeyLen     = 32
)

var errVaultPassword = errors.New("密码错误，或账号库文件已损坏")

// Account is one Google Drive account. Config is a complete rclone config
// containing exactly one remote named ID. Persistent accounts are stored in
// the encrypted vault; ephemeral accounts live only in memory.
type Account struct {
	ID           string `json:"id"`
	Label        string `json:"label"`
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	Config       string `json:"config"`
	Created      string `json:"created,omitempty"`
	LastUsed     string `json:"last_used,omitempty"`

	Persistent bool `json:"-"`
}

type vaultData struct {
	Version             int       `json:"version"`
	Accounts            []Account `json:"accounts"`
	DefaultClientID     string    `json:"default_client_id,omitempty"`
	DefaultClientSecret string    `json:"default_client_secret,omitempty"`
}

// Vault is an encrypted file containing zero or more accounts.
type Vault struct {
	Path                string
	Exists              bool
	Unlocked            bool
	Key                 []byte
	Salt                []byte
	Iter                int
	Accounts            []Account
	DefaultClientID     string
	DefaultClientSecret string
}

func NewVault(path string) *Vault {
	v := &Vault{Path: path, Iter: vaultIterations}
	if _, err := os.Lstat(path); err == nil {
		v.Exists = true
	}
	return v
}

func (v *Vault) RefreshExists() {
	_, err := os.Lstat(v.Path)
	v.Exists = err == nil
}

func (v *Vault) Create(password []byte, accounts []Account) error {
	return v.CreateWithClient(password, accounts, "", "")
}

func (v *Vault) CreateWithClient(password []byte, accounts []Account, clientID, clientSecret string) error {
	if v.Exists {
		return errors.New("加密账号库已存在")
	}
	if err := ensureVaultDir(v.Path); err != nil {
		return err
	}
	salt := make([]byte, vaultSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return fmt.Errorf("无法生成随机盐: %w", err)
	}
	key, err := deriveVaultKey(password, salt, vaultIterations)
	if err != nil {
		return err
	}
	v.Key = key
	v.Salt = salt
	v.Iter = vaultIterations
	v.Accounts = accounts
	v.DefaultClientID = clientID
	v.DefaultClientSecret = clientSecret
	v.Unlocked = true
	if err := v.Save(); err != nil {
		v.Unlocked = false
		zeroBytes(v.Key)
		v.Key = nil
		return err
	}
	return nil
}

func (v *Vault) Unlock(password []byte) error {
	v.Unlocked = false
	zeroBytes(v.Key)
	v.Key = nil
	fi, err := os.Lstat(v.Path)
	if err != nil {
		return fmt.Errorf("无法读取加密账号库: %w", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return errors.New("账号库文件不能是符号链接")
	}
	if !fi.Mode().IsRegular() {
		return errors.New("账号库路径不是普通文件")
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(v.Path, 0o600); err != nil {
			return fmt.Errorf("账号库权限不安全且无法修复: %w", err)
		}
	}
	data, err := os.ReadFile(v.Path)
	if err != nil {
		return fmt.Errorf("无法读取加密账号库: %w", err)
	}
	accounts, defaultID, defaultSecret, key, salt, iter, err := decryptVault(data, password)
	if err != nil {
		return err
	}
	for i := range accounts {
		accounts[i].Persistent = true
	}
	zeroBytes(v.Key)
	v.Key = key
	v.Salt = salt
	v.Iter = iter
	v.Accounts = accounts
	v.DefaultClientID = defaultID
	v.DefaultClientSecret = defaultSecret
	v.Unlocked = true
	v.Exists = true
	return nil
}

func (v *Vault) Save() error {
	if fi, err := os.Lstat(v.Path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return errors.New("账号库文件不能是符号链接")
		}
		if !fi.Mode().IsRegular() {
			return errors.New("账号库路径不是普通文件")
		}
	}
	if !v.Unlocked || len(v.Key) != vaultKeyLen {
		return errors.New("账号库尚未解锁")
	}
	if err := ensureVaultDir(v.Path); err != nil {
		return err
	}
	data, err := encryptVault(v.Accounts, v.DefaultClientID, v.DefaultClientSecret, v.Key, v.Salt, v.Iter)
	if err != nil {
		return err
	}
	tmp := v.Path + ".tmp"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("无法写入账号库临时文件: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("写入账号库失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("同步账号库失败: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("关闭账号库失败: %w", err)
	}
	if err := os.Rename(tmp, v.Path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("保存账号库失败: %w", err)
	}
	v.Exists = true
	return nil
}

func (v *Vault) Reset() error {
	err := os.Remove(v.Path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删除加密账号库失败: %w", err)
	}
	zeroBytes(v.Key)
	v.Key = nil
	v.Salt = nil
	v.Accounts = nil
	v.DefaultClientID = ""
	v.DefaultClientSecret = ""
	v.Unlocked = false
	v.Exists = false
	return nil
}

func ensureVaultDir(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("无法创建配置目录: %w", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("无法检查配置目录: %w", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return errors.New("配置目录不能是符号链接")
	}
	if !fi.IsDir() {
		return errors.New("配置路径不是目录")
	}
	return nil
}

func deriveVaultKey(password, salt []byte, iter int) ([]byte, error) {
	key, err := pbkdf2.Key(sha256.New, string(password), salt, iter, vaultKeyLen)
	if err != nil {
		return nil, fmt.Errorf("无法派生加密密钥: %w", err)
	}
	return key, nil
}

func encryptVault(accounts []Account, defaultID, defaultSecret string, key, salt []byte, iter int) ([]byte, error) {
	if len(key) != vaultKeyLen || len(salt) != vaultSaltLen || iter < 1 {
		return nil, errors.New("账号库加密参数无效")
	}
	plain, err := json.Marshal(vaultData{Version: vaultVersion, Accounts: accounts, DefaultClientID: defaultID, DefaultClientSecret: defaultSecret})
	if err != nil {
		return nil, fmt.Errorf("序列化账号库失败: %w", err)
	}
	header := make([]byte, 0, len(vaultMagic)+vaultSaltLen+4)
	header = append(header, vaultMagic...)
	header = append(header, salt...)
	var iterBuf [4]byte
	binary.BigEndian.PutUint32(iterBuf[:], uint32(iter))
	header = append(header, iterBuf[:]...)

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("初始化加密算法失败: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("初始化 GCM 失败: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("无法生成随机 nonce: %w", err)
	}
	ciphertext := gcm.Seal(nil, nonce, plain, header)
	out := make([]byte, 0, len(header)+len(nonce)+len(ciphertext))
	out = append(out, header...)
	out = append(out, nonce...)
	out = append(out, ciphertext...)
	return out, nil
}

func decryptVault(data, password []byte) ([]Account, string, string, []byte, []byte, int, error) {
	headerLen := len(vaultMagic) + vaultSaltLen + 4
	if len(data) < headerLen+12+16 {
		return nil, "", "", nil, nil, 0, errVaultPassword
	}
	if string(data[:len(vaultMagic)]) != vaultMagic {
		return nil, "", "", nil, nil, 0, errors.New("不是本程序的账号库文件")
	}
	salt := append([]byte(nil), data[len(vaultMagic):len(vaultMagic)+vaultSaltLen]...)
	iter := int(binary.BigEndian.Uint32(data[len(vaultMagic)+vaultSaltLen : headerLen]))
	if iter < 10000 || iter > 5000000 {
		return nil, "", "", nil, nil, 0, errors.New("账号库参数异常")
	}
	key, err := deriveVaultKey(password, salt, iter)
	if err != nil {
		return nil, "", "", nil, nil, 0, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		zeroBytes(key)
		return nil, "", "", nil, nil, 0, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		zeroBytes(key)
		return nil, "", "", nil, nil, 0, err
	}
	nonce := data[headerLen : headerLen+gcm.NonceSize()]
	ciphertext := data[headerLen+gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ciphertext, data[:headerLen])
	if err != nil {
		zeroBytes(key)
		return nil, "", "", nil, nil, 0, errVaultPassword
	}
	var vd vaultData
	if err := json.Unmarshal(plain, &vd); err != nil {
		zeroBytes(key)
		return nil, "", "", nil, nil, 0, errors.New("账号库内容损坏")
	}
	if vd.Version != vaultVersion {
		zeroBytes(key)
		return nil, "", "", nil, nil, 0, fmt.Errorf("不支持的账号库版本: %d", vd.Version)
	}
	for i := range vd.Accounts {
		vd.Accounts[i].Persistent = true
	}
	return vd.Accounts, vd.DefaultClientID, vd.DefaultClientSecret, key, salt, iter, nil
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
