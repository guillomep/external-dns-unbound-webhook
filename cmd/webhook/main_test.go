package main

import (
	"testing"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

func TestConfigureLogLevel(t *testing.T) {
	original := log.GetLevel()
	t.Cleanup(func() { log.SetLevel(original) })

	assert.NoError(t, configureLogLevel("debug"))
	assert.Equal(t, log.DebugLevel, log.GetLevel())
	assert.Error(t, configureLogLevel("not-a-level"))
}
