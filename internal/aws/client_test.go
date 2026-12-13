package aws

import "testing"

func TestParseDescribeInstancesStatusUsesNameTag(t *testing.T) {
	raw := []byte(`{
		"Reservations": [{
			"Instances": [{
				"InstanceId": "i-0abc123def456",
				"InstanceType": "g4dn.xlarge",
				"PublicIpAddress": "54.169.10.20",
				"InstanceLifecycle": "spot",
				"State": {"Name": "running"},
				"Tags": [
					{"Key": "ManagedBy", "Value": "cloudrig-slint"},
					{"Key": "Name", "Value": "cloudrig-secondary"}
				]
			}]
		}]
	}`)

	st, err := parseDescribeInstancesStatus(raw, "i-0abc123def456", "ap-southeast-1")
	if err != nil {
		t.Fatalf("parseDescribeInstancesStatus error: %v", err)
	}
	if !st.Exists {
		t.Fatalf("expected Exists=true")
	}
	if st.InstanceID != "i-0abc123def456" {
		t.Fatalf("InstanceID = %q, want i-0abc123def456", st.InstanceID)
	}
	if st.Name != "cloudrig-secondary" {
		t.Fatalf("Name = %q, want cloudrig-secondary", st.Name)
	}
	if st.Status != "RUNNING" {
		t.Fatalf("Status = %q, want RUNNING", st.Status)
	}
	if !st.Spot {
		t.Fatalf("expected Spot=true")
	}
}

func TestParseDescribeInstancesStatusEmptyReturnsNotFound(t *testing.T) {
	raw := []byte(`{"Reservations": []}`)
	st, err := parseDescribeInstancesStatus(raw, "i-missing", "ap-southeast-1")
	if err != nil {
		t.Fatalf("parseDescribeInstancesStatus error: %v", err)
	}
	if st.Exists {
		t.Fatalf("expected Exists=false")
	}
	if st.Status != "NOT_FOUND" {
		t.Fatalf("Status = %q, want NOT_FOUND", st.Status)
	}
	if st.Name != "i-missing" {
		t.Fatalf("Name = %q, want i-missing", st.Name)
	}
}
