package main

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"time"

	"github.com/sirupsen/logrus"
)

const maxBodyBytes = 16 * 1024

// Event is the subset of mc-router's webhook payload used here
type Event struct {
	Event     string    `json:"event"`
	Timestamp time.Time `json:"timestamp"`
	Status    string    `json:"status"`
	Server    string    `json:"server"`
	Client    *struct {
		Host string `json:"host"`
		Port int    `json:"port"`
	} `json:"client"`
	Player *struct {
		Name string `json:"name"`
		Uuid string `json:"uuid"`
	} `json:"player"`
}

func webhookHandler(stats *Stats, token string) http.Handler {
	expected := []byte("Bearer " + token)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), expected) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		var event Event
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&event); err != nil {
			logrus.WithError(err).Debug("Invalid webhook payload")
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		stats.Record(event)
		w.WriteHeader(http.StatusNoContent)
	})
}
