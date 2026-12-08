// sign-manifest 给服务端升级清单 version.json 加 Ed25519 签名。
//
// 生成密钥（只执行一次，妥善保存私钥到 GitHub Secret UPDATE_SIGNING_KEY）：
//
//	go run ./cmd/sign-manifest -gen
//
// 签名：
//
//	go run ./cmd/sign-manifest -in dist/version.json -key "$UPDATE_SIGNING_KEY"
//
// 公钥填到控制台「设置 → 服务端自升级 → 签名公钥」或
// server.update_public_key。私钥只放 CI Secret，不要提交仓库。
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/iflyelf/upgrade_mgr/internal/serverupdate"
)

func main() {
	var (
		in  = flag.String("in", "", "version.json 路径")
		key = flag.String("key", "", "Ed25519 私钥：base64 32 字节 seed 或 64 字节 private key")
		gen = flag.Bool("gen", false, "生成一对 Ed25519 密钥并打印")
	)
	flag.Parse()
	if *gen {
		seed := make([]byte, ed25519.SeedSize)
		if _, err := rand.Read(seed); err != nil {
			fatal("生成密钥失败: %v", err)
		}
		priv := ed25519.NewKeyFromSeed(seed)
		pub := priv.Public().(ed25519.PublicKey)
		fmt.Printf("private_key=%s\n", base64.StdEncoding.EncodeToString(seed))
		fmt.Printf("public_key=%s\n", base64.StdEncoding.EncodeToString(pub))
		return
	}
	if *in == "" || *key == "" {
		fatal("用法: sign-manifest -in version.json -key <base64 私钥>；或 -gen 生成密钥")
	}
	raw, err := base64.StdEncoding.DecodeString(*key)
	if err != nil {
		fatal("私钥 base64 解码失败: %v", err)
	}
	var priv ed25519.PrivateKey
	switch len(raw) {
	case ed25519.SeedSize:
		priv = ed25519.NewKeyFromSeed(raw)
	case ed25519.PrivateKeySize:
		priv = ed25519.PrivateKey(raw)
	default:
		fatal("私钥长度必须为 32（seed）或 64 字节")
	}
	data, err := os.ReadFile(*in)
	if err != nil {
		fatal("读取清单失败: %v", err)
	}
	var m serverupdate.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		fatal("解析清单失败: %v", err)
	}
	m.Signature = base64.StdEncoding.EncodeToString(
		ed25519.Sign(priv, serverupdate.CanonicalManifestBytes(m)))
	m.KeyID = serverupdate.KeyID(priv.Public().(ed25519.PublicKey))
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		fatal("序列化清单失败: %v", err)
	}
	if err := os.WriteFile(*in, append(out, '\n'), 0o644); err != nil {
		fatal("写入清单失败: %v", err)
	}
	fmt.Printf("已签名 %s（key_id=%s）\n", *in, m.KeyID)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "sign-manifest: "+format+"\n", args...)
	os.Exit(1)
}
