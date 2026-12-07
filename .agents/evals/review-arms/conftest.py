"""Run isolated tests without requiring a host user systemd bus."""
import pytest


@pytest.fixture(autouse=True)
def unscoped_test_bifrost(monkeypatch):
    monkeypatch.setenv('REVIEW_ARMS_TEST_UNSCOPED', '1')
