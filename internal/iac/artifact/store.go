// Package artifact 是日志与 plan 文件的存放处。
//
// 为什么日志不进 PG：一次 plan 的日志常有几 MB，逐行入库会同时拖慢主库和备份，
// 而它的访问模式是「按 run 整段读」，不是「按行查」。
//
// 两种驱动：
//   - local：单机 / 开发 / 共享 PVC，零依赖；
//   - s3：MinIO、阿里云 OSS、腾讯云 COS、AWS S3 都通过 S3 兼容接口接入。
//
// 键空间约定（与 state 的桶分开）：
//
//	<workspace>/<run_id>.log
//	<workspace>/<run_id>.tfplan
package artifact

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type Store interface {
	Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
}

type Config struct {
	Dir       string // local 驱动
	Endpoint  string // s3 驱动，如 minio.ops-hub.svc:9000
	Bucket    string
	AccessKey string
	SecretKey string
	UseSSL    bool
	Region    string
}

// Open 按配置选驱动。两个都配了时优先 s3 —— 生产上不会想把日志留在节点本地。
func Open(cfg Config) (Store, error) {
	if cfg.Endpoint != "" {
		return newS3(cfg)
	}
	if cfg.Dir == "" {
		return nil, errors.New("没有配置日志存储：给 ARTIFACT_DIR 或 ARTIFACT_S3_ENDPOINT")
	}
	if err := os.MkdirAll(cfg.Dir, 0o750); err != nil {
		return nil, fmt.Errorf("创建日志目录: %w", err)
	}
	return &local{base: cfg.Dir}, nil
}

// ---------- local ----------

type local struct{ base string }

// resolve 防路径穿越：key 来自数据库，但仍不该相信它。
func (l *local) resolve(key string) (string, error) {
	clean := filepath.Clean("/" + key)
	if strings.Contains(clean, "..") {
		return "", errors.New("非法的 key")
	}
	return filepath.Join(l.base, clean), nil
}

func (l *local) Put(_ context.Context, key string, r io.Reader, _ int64, _ string) error {
	p, err := l.resolve(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	// 先写临时文件再 rename：读到半个日志比没有日志更难排查。
	tmp := p + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (l *local) Get(_ context.Context, key string) (io.ReadCloser, error) {
	p, err := l.resolve(key)
	if err != nil {
		return nil, err
	}
	return os.Open(p)
}

func (l *local) Delete(_ context.Context, key string) error {
	p, err := l.resolve(key)
	if err != nil {
		return err
	}
	err = os.Remove(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// ---------- s3 ----------

type s3Store struct {
	cli    *minio.Client
	bucket string
}

func newS3(cfg Config) (Store, error) {
	endpoint := cfg.Endpoint
	useSSL := cfg.UseSSL
	// 允许直接写 https://host:port，免得再让人拆一遍
	if u, err := url.Parse(endpoint); err == nil && u.Scheme != "" {
		endpoint = u.Host
		useSSL = u.Scheme == "https"
	}
	if cfg.Bucket == "" {
		return nil, errors.New("ARTIFACT_S3_BUCKET 未设置")
	}
	cli, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: useSSL,
		Region: cfg.Region,
	})
	if err != nil {
		return nil, fmt.Errorf("连接对象存储: %w", err)
	}
	return &s3Store{cli: cli, bucket: cfg.Bucket}, nil
}

func (s *s3Store) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	_, err := s.cli.PutObject(ctx, s.bucket, key, r, size, minio.PutObjectOptions{ContentType: contentType})
	return err
}

func (s *s3Store) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	o, err := s.cli.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	return o, nil
}

func (s *s3Store) Delete(ctx context.Context, key string) error {
	return s.cli.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
}
