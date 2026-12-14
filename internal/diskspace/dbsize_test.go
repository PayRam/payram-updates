package diskspace

import (
	"context"
	"testing"
)

func TestNewDBSizeChecker(t *testing.T) {
	// Test with empty dockerBin (should default to "docker")
	checker := NewDBSizeChecker("")
	if checker.DockerBin != "docker" {
		t.Errorf("Expected default docker bin to be 'docker', got %s", checker.DockerBin)
	}

	// Test with custom dockerBin
	custom := "/usr/local/bin/docker"
	checker = NewDBSizeChecker(custom)
	if checker.DockerBin != custom {
		t.Errorf("Expected docker bin to be %s, got %s", custom, checker.DockerBin)
	}
}

func TestGetDatabaseSize_InvalidContainer(t *testing.T) {
	checker := NewDBSizeChecker("docker")
	ctx := context.Background()

	dbConfig := &DBConfig{
		Host:     "localhost",
		Port:     "5432",
		Database: "testdb",
		Username: "testuser",
		Password: "testpass",
	}

	// This should fail because the container doesn't exist
	_, err := checker.GetDatabaseSize(ctx, "nonexistent-container", dbConfig)
	if err == nil {
		t.Error("Expected error for nonexistent container, got nil")
	}
}
