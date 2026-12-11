package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"time"

	"github.com/CoreMatch/Vicar/bridgeapi"
)

func upload(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: vicar-sdk-upload <Armorial Core base URL> <vicar-sdk.tar.gz>")
	}
	token, err := bridgeapi.Token("ARMORIAL_SDK_TOKEN")
	if err != nil {
		return err
	}
	base, err := bridgeapi.ServiceURL(args[0], false)
	if err != nil {
		return err
	}
	archive, err := os.Open(args[1])
	if err != nil {
		return err
	}
	defer archive.Close()
	var buffer bytes.Buffer
	body := multipart.NewWriter(&buffer)
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="package"; filename="vicar-sdk.tar.gz"`)
	header.Set("Content-Type", "application/gzip")
	file, err := body.CreatePart(header)
	if err != nil {
		return err
	}
	const limit = 8 * 1024 * 1024
	n, err := io.Copy(file, io.LimitReader(archive, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return errors.New("SDK package exceeds the upload limit")
	}
	if err := body.Close(); err != nil {
		return err
	}
	req, err := http.NewRequest("POST", base+"/services/sdk-packages", &buffer)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", body.FormDataContentType())
	reply, err := bridgeapi.Client(30 * time.Second).Do(req)
	if err != nil {
		return err
	}
	defer reply.Body.Close()
	if reply.StatusCode == 409 {
		return errors.New("Armorial already has a Vicar SDK package")
	}
	var result struct {
		Success bool `json:"success"`
	}
	if reply.StatusCode != 201 || bridgeapi.Decode(reply.Body, 8192, &result) != nil || !result.Success {
		return fmt.Errorf("Armorial SDK upload failed (HTTP %d)", reply.StatusCode)
	}
	fmt.Println("Vicar SDK uploaded to Armorial.")
	return nil
}

func main() {
	if err := upload(os.Args[1:]); err != nil {
		slog.Error("SDK upload failed", "error", err)
		os.Exit(1)
	}
}
