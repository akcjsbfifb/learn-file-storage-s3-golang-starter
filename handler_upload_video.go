package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/bootdotdev/learn-file-storage-s3-golang-starter/internal/auth"
	"github.com/bootdotdev/learn-file-storage-s3-golang-starter/internal/database"
	"github.com/google/uuid"
)

func (cfg *apiConfig) handlerUploadVideo(w http.ResponseWriter, r *http.Request) {
	maxLimit := 1 << 30
	http.MaxBytesReader(w, r.Body, int64(maxLimit))

	videoID, err := uuid.Parse(r.PathValue("videoID"))
	if err != nil {
		respondWithError(w, http.StatusBadRequest, "Invalid ID", err)
		return
	}
	token, err := auth.GetBearerToken(r.Header)
	if err != nil {
		respondWithError(w, http.StatusUnauthorized, "Couldn't find JWT", err)
		return
	}

	userID, err := auth.ValidateJWT(token, cfg.jwtSecret)
	if err != nil {
		respondWithError(w, http.StatusUnauthorized, "Couldn't validate JWT", err)
		return
	}

	video, err := cfg.db.GetVideo(videoID)
	if err != nil || video.UserID != userID {
		respondWithError(w, http.StatusUnauthorized, "coulndt authorize user", err)
		return
	}

	file, header, err := r.FormFile("video")
	if err != nil {
		respondWithError(w, http.StatusBadRequest, "Unable to parse form file", err)
		return
	}
	defer file.Close()

	mediaType, _, err := mime.ParseMediaType(header.Header.Get("Content-Type"))
	if err != nil {
		respondWithError(w, http.StatusBadRequest, "Invalid Content-Type", err)
		return
	}
	exts, err := mime.ExtensionsByType(mediaType)
	if err != nil || len(exts) == 0 {
		respondWithError(w, http.StatusBadRequest, "Unsupported media type", err)
		return
	}
	_, sub, _ := strings.Cut(mediaType, "/")
	ext := "." + sub
	if !slices.Contains(exts, ext) {
		ext = exts[0]
	}

	random := make([]byte, 32)
	_, err = rand.Read(random)
	if err != nil {
		respondWithError(w, http.StatusInternalServerError, "Couldn't generate file name", err)
		return
	}
	fileName := base64.RawURLEncoding.EncodeToString(random)

	osFile, err := os.CreateTemp("", "tubely-upload.mp4")
	if err != nil {
		respondWithError(w, http.StatusBadRequest, "couldnt create file", err)
		return
	}
	defer os.Remove(osFile.Name())
	defer osFile.Close()

	if _, err := io.Copy(osFile, file); err != nil {
		respondWithError(w, http.StatusInternalServerError, "Couldn't save file", err)
		return
	}

	aspectRatio, err := getVideoAspectRatio(osFile.Name())
	if err != nil {
		respondWithError(w, http.StatusInternalServerError, "Couldn't determine aspect ratio", err)
		return
	}

	processedPath, err := processVideoForFastStart(osFile.Name())
	if err != nil {
		respondWithError(w, http.StatusInternalServerError, "couldnt process file", err)
		return
	}
	defer os.Remove(processedPath)

	processedFile, err := os.Open(processedPath)
	if err != nil {
		respondWithError(w, http.StatusInternalServerError, "couldnt open processed file", err)
		return
	}
	defer processedFile.Close()

	prefix := "other"
	switch aspectRatio {
	case "16:9":
		prefix = "landscape"
	case "9:16":
		prefix = "portrait"
	}
	key := fmt.Sprintf("%s/%s%s", prefix, fileName, ext)

	_, err = cfg.s3Client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket:      &cfg.s3Bucket,
		Key:         &key,
		Body:        processedFile,
		ContentType: &mediaType,
	})
	if err != nil {
		respondWithError(w, http.StatusBadGateway, "couldnt put file to s3", err)
		return
	}

	videoURL := fmt.Sprintf("%v,%v", cfg.s3Bucket, key)

	video.VideoURL = &videoURL
	err = cfg.db.UpdateVideo(video)
	if err != nil {
		respondWithError(w, http.StatusUnauthorized, "problem updating db", err)
		return
	}

	presigned, err := cfg.dbVideoToSignedVideo(video)
	if err != nil {
		respondWithError(w, http.StatusUnauthorized, "couldnt generate presigned url", err)
		return
	}

	respondWithJSON(w, http.StatusOK, presigned)
}

func getVideoAspectRatio(filePath string) (string, error) {
	cmd := exec.Command("ffprobe", "-v", "error", "-print_format", "json", "-show_streams", filePath)
	var buffer bytes.Buffer
	cmd.Stdout = &buffer

	if err := cmd.Run(); err != nil {
		return "", err
	}

	type stream struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	}
	var output struct {
		Streams []stream `json:"streams"`
	}
	if err := json.Unmarshal(buffer.Bytes(), &output); err != nil {
		return "", err
	}

	width, height := 0, 0
	for _, s := range output.Streams {
		if s.Width > 0 && s.Height > 0 {
			width = s.Width
			height = s.Height
			break
		}
	}
	if width == 0 || height == 0 {
		return "", fmt.Errorf("no video stream found")
	}

	ratio := float64(width) / float64(height)
	if ratio > 1.7 && ratio < 1.8 {
		return "16:9", nil
	}
	if ratio > 0.5 && ratio < 0.6 {
		return "9:16", nil
	}
	return "other", nil
}

func processVideoForFastStart(filepath string) (string, error) {
	processingFilePath := string(fmt.Append([]byte(filepath), ".processing"))

	cmd := exec.Command("ffmpeg", "-i", filepath, "-c", "copy", "-movflags", "faststart", "-f", "mp4", processingFilePath)
	if err := cmd.Run(); err != nil {
		return "", err
	}

	return processingFilePath, nil
}

func generatePresignedURL(s3Client *s3.Client, bucket, key string, expireTime time.Duration) (string, error) {
	presignClient := s3.NewPresignClient(s3Client)

	input := s3.GetObjectInput{
		Bucket: &bucket,
		Key:    &key,
	}
	presignReq, err := presignClient.PresignGetObject(context.Background(), &input, s3.WithPresignExpires(expireTime))
	if err != nil {
		return "", err
	}

	return presignReq.URL, nil
}

func (cfg *apiConfig) dbVideoToSignedVideo(video database.Video) (database.Video, error) {
	if video.VideoURL == nil {
		return video, nil
	}
	split := strings.Split(*video.VideoURL, ",")

	if len(split) < 2 {
		return database.Video{}, errors.New("couldnt find bucket and key")
	}
	bucket := split[0]
	key := split[1]

	presignedURL, err := generatePresignedURL(cfg.s3Client, bucket, key, time.Minute*5)
	if err != nil {
		return database.Video{}, errors.New("couldng generate presigned url")
	}

	video.VideoURL = &presignedURL

	return video, nil
}
