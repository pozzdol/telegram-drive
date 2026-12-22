// Entry point: load config, open the DB, log in to Telegram, serve HTTP.
//
//	telegram-drive              serve the API (and the UI, in release builds)
//	telegram-drive login        log in to Telegram once (asks for the code) and set up the storage channel
//	telegram-drive admin NAME   create or reset an admin account; reads the password from stdin
//	telegram-drive s3 …         access keys for the S3 API: add BUCKET, list, revoke KEY
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"telegram-drive/app"
	"telegram-drive/app/controllers/auth"
	"telegram-drive/app/controllers/file"
	"telegram-drive/app/controllers/s3"
	"telegram-drive/app/controllers/upload"
	"telegram-drive/app/models"
	"telegram-drive/app/routes"
	"telegram-drive/app/utils/tgclient"
	"telegram-drive/config"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	if len(os.Args) > 1 && os.Args[1] != "serve" {
		if err := command(cfg, os.Args[1:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := cfg.NeedTelegram(); err != nil {
		log.Fatal(err)
	}
	for _, dir := range []string{cfg.UploadDir(), cfg.ThumbDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			log.Fatal(err)
		}
	}
	db, err := models.Open(cfg.DatabaseURL)
	if err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	tg := newTelegram(cfg)
	err = tg.Run(ctx, cfg.TelegramPhone, cfg.TelegramChannelID, func(ctx context.Context) error {
		a := &app.App{Ctx: ctx, DB: db, TG: tg, MaxUpload: cfg.MaxUploadMB << 20, UploadDir: cfg.UploadDir(), ThumbDir: cfg.ThumbDir(), Origin: cfg.AllowedOrigin, BotToken: cfg.TelegramBotToken, BotName: cfg.TelegramBotName}
		upload.Controller{App: a}.Resume()
		go file.Controller{App: a}.BackfillTakenAt()
		go file.Controller{App: a}.WatchMissing(6 * time.Hour)
		go file.Controller{App: a}.WatchTrash(time.Hour)
		go file.Controller{App: a}.WatchVersions(time.Hour)

		ctx, cancel := context.WithCancel(ctx) // one server failing stops the other
		defer cancel()
		serve := func(name, port string, h http.Handler) error {
			srv := &http.Server{Addr: cfg.Host + ":" + port, Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
			go func() {
				<-ctx.Done()
				srv.Shutdown(context.Background())
			}()
			log.Printf("%s on %s", name, srv.Addr)
			if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				cancel()
				return err
			}
			return nil
		}
		s3Done := make(chan error, 1)
		if cfg.S3Port == "" {
			s3Done <- nil
		} else {
			if a.S3Master, err = models.LoadS3Master(cfg.S3KeyPath()); err != nil {
				return err
			}
			s3C, err := s3.New(a)
			if err != nil {
				return err
			}
			go s3C.Watch()
			go func() { s3Done <- serve("S3 API", cfg.S3Port, s3C) }()
		}
		return errors.Join(serve("listening", cfg.Port, routes.New(a)), <-s3Done)
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}

// newTelegram makes the Telegram client; a storage channel it creates is remembered in data/.
func newTelegram(cfg config.Config) *tgclient.Client {
	tg := tgclient.New(cfg.TelegramAPIID, cfg.TelegramAPIHash, cfg.SessionPath())
	tg.OnNewChannel = func(id int64) error {
		return os.WriteFile(cfg.ChannelIDPath(), []byte(strconv.FormatInt(id, 10)+"\n"), 0o600)
	}
	return tg
}

func command(cfg config.Config, args []string) error {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	switch args[0] {
	case "login":
		if err := cfg.NeedTelegram(); err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return newTelegram(cfg).Run(ctx, cfg.TelegramPhone, cfg.TelegramChannelID, func(context.Context) error {
			fmt.Println("Telegram login OK.")
			return nil
		})
	case "s3":
		return s3Command(cfg, args[1:])
	case "admin":
		if len(args) != 2 || len(strings.TrimSpace(args[1])) < 3 {
			return errors.New("usage: telegram-drive admin USERNAME   (password on stdin, at least 8 characters)")
		}
		pw, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && pw == "" {
			return errors.New("read password from stdin")
		}
		pw = strings.TrimRight(pw, "\r\n")
		db, err := models.Open(cfg.DatabaseURL)
		if err != nil {
			return err
		}
		defer db.Close()
		hash, err := auth.HashPassword(pw)
		if err != nil {
			return err
		}
		name := strings.TrimSpace(args[1])
		if _, err := db.Exec(`INSERT INTO users (id, username, password_hash, is_admin) VALUES ($1, $2, $3, true)
			ON CONFLICT (username) DO UPDATE SET password_hash = EXCLUDED.password_hash, is_admin = true`, models.NewID(), name, hash); err != nil {
			return err
		}
		db.Exec(`DELETE FROM sessions WHERE user_id = (SELECT id FROM users WHERE username = $1)`, name)
		fmt.Printf("Admin %q is ready.\n", name)
		return nil
	}
	return fmt.Errorf("unknown command %q (use: serve, login, admin USERNAME, s3)", args[0])
}

// s3Command manages access keys. Each opens one bucket; the server need not restart.
func s3Command(cfg config.Config, args []string) error {
	usage := errors.New("usage: telegram-drive s3 add BUCKET | list | revoke ACCESS_KEY_ID")
	if len(args) == 0 || len(args) != map[string]int{"add": 2, "list": 1, "revoke": 2}[args[0]] {
		return usage
	}
	db, err := models.Open(cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer db.Close()
	switch args[0] {
	case "add":
		master, err := models.LoadS3Master(cfg.S3KeyPath())
		if err != nil {
			return err
		}
		id, err := models.AddS3Key(db, args[1])
		if err != nil {
			return err
		}
		fmt.Printf("Bucket:            %s\nAccess key ID:     %s\nSecret access key: %s\n", args[1], id, models.S3Secret(master, id))
	case "list":
		rows, err := db.Query(`SELECT b.name, coalesce(k.id, '(no key)'), (SELECT count(*) FROM s3_objects o WHERE o.bucket = b.name),
			(SELECT coalesce(sum(size), 0)::bigint FROM s3_objects o WHERE o.bucket = b.name)
			FROM s3_buckets b LEFT JOIN s3_keys k ON k.bucket = b.name ORDER BY b.name, k.created_at`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var bucket, key string
			var n, size int64
			if err := rows.Scan(&bucket, &key, &n, &size); err != nil {
				return err
			}
			fmt.Printf("%-24s %-22s %6d objects %8d MiB\n", bucket, key, n, size>>20)
		}
		return rows.Err()
	case "revoke":
		res, err := db.Exec(`DELETE FROM s3_keys WHERE id = $1`, args[1])
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errors.New("no such access key")
		}
		fmt.Println("Revoked. The bucket and its objects are kept.")
	}
	return nil
}
