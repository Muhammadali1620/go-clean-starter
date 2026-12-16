// Package firebase is the optional push module. Push is enabled only when the Firebase service
// account file (FIREBASE_CREDENTIALS_FILE) exists and loads; otherwise every mode starts with
// push disabled and one log line says why. It never fails a start.
package firebase

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	firebasesdk "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/messaging"
	"google.golang.org/api/option"
)

// ErrPushDisabled is returned by a disabled sender.
var ErrPushDisabled = errors.New("push notifications are disabled")

// Message is one push notification.
type Message struct {
	Title string
	Body  string
	Data  map[string]string
}

// PushSender sends push notifications to device tokens.
type PushSender interface {
	// Enabled reports whether pushes are really sent.
	Enabled() bool
	// Send sends msg to one device token. A disabled sender returns ErrPushDisabled.
	Send(ctx context.Context, token string, msg Message) error
}

// NewPushSender loads the credentials file at path and returns a sender. A missing, unreadable or
// invalid file gives a disabled sender and one log line naming the setting, never the path's
// contents; it is never an error.
func NewPushSender(ctx context.Context, path string) PushSender {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		log.Println("push disabled: the FIREBASE_CREDENTIALS_FILE file was not found")
		return disabled{}
	case err != nil || !info.Mode().IsRegular():
		log.Println("push disabled: FIREBASE_CREDENTIALS_FILE is not a readable regular file")
		return disabled{}
	}
	credentials, err := os.ReadFile(path)
	if err != nil {
		log.Println("push disabled: FIREBASE_CREDENTIALS_FILE could not be read")
		return disabled{}
	}
	app, err := firebasesdk.NewApp(ctx, nil, option.WithAuthCredentialsJSON(option.ServiceAccount, credentials))
	if err != nil {
		log.Println("push disabled: the FIREBASE_CREDENTIALS_FILE credentials could not be loaded")
		return disabled{}
	}
	client, err := app.Messaging(ctx)
	if err != nil {
		log.Println("push disabled: the Firebase messaging client could not be created")
		return disabled{}
	}
	log.Println("push enabled")
	return &fcmSender{client: client}
}

// Disabled returns a sender that sends nothing (tests and modes without push).
func Disabled() PushSender { return disabled{} }

type disabled struct{}

func (disabled) Enabled() bool { return false }

func (disabled) Send(context.Context, string, Message) error { return ErrPushDisabled }

type fcmSender struct {
	client *messaging.Client
}

func (s *fcmSender) Enabled() bool { return true }

func (s *fcmSender) Send(ctx context.Context, token string, msg Message) error {
	_, err := s.client.Send(ctx, &messaging.Message{
		Token:        token,
		Notification: &messaging.Notification{Title: msg.Title, Body: msg.Body},
		Data:         msg.Data,
	})
	if err != nil {
		return fmt.Errorf("send push: %w", err)
	}
	return nil
}
