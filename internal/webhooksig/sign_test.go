package webhooksig

import "testing"

func TestRFC17StandardWebhookVectors(t *testing.T) {
	secret, err := ParseSecret("whsec_QEFCQ0RFRkdISUpLTE1OT1BRUlNUVVZXWFlaW1xdXl8=")
	if err != nil {
		t.Fatalf("ParseSecret failed: %v", err)
	}

	raw1 := []byte(`{"event":"auth.request","protocol_version":1,"challenge":"8PHy8/T19vf4+fr7/P3+/w==","job_id":"job_01JRFC17DEMO0001","device_id_hash":"sha256:c4f95092cdbff9b7535d3842db929eb711cf6d0f79643acca42dd91c56c75c72","key_id":"k1","trigger_mode":"automatic","authorization_timeout_sec":300}`)
	sig1, err := Sign("msg_01JRFC17VECTOR0000000001", 1798256400, raw1, secret)
	if err != nil {
		t.Fatal(err)
	}
	want1 := "v1,ZXzUZVaWXyGzfmAUVefqGK4Af+pjZ5eT/2IF762UquI="
	if sig1 != want1 {
		t.Fatalf("Vector A sig = %q, want %q", sig1, want1)
	}
	if err := Verify("msg_01JRFC17VECTOR0000000001", 1798256400, raw1, sig1, secret); err != nil {
		t.Fatalf("Vector A verify failed: %v", err)
	}

	raw2 := []byte(`{"event":"auth.confirmed","protocol_version":1,"challenge":"4OHi4+Tl5ufo6err7O3u7w==","job_id":"job_01JRFC17DEMO0001","device_id_hash":"sha256:c4f95092cdbff9b7535d3842db929eb711cf6d0f79643acca42dd91c56c75c72","trigger":"transfer_started"}`)
	sig2, err := Sign("msg_01JRFC17VECTOR0000000002", 1798256412, raw2, secret)
	if err != nil {
		t.Fatal(err)
	}
	want2 := "v1,Pn9oJPphpM5vdCjj7TKmJBffDUwt+f7AJVggloKkM9w="
	if sig2 != want2 {
		t.Fatalf("Vector B sig = %q, want %q", sig2, want2)
	}

	// Dual-key rotation: signature signed with primary + secondary verifies with secondary alone.
	alt, err := ParseSecret("whsec_MDAwMTExMjIyMzMzNDQ0NTU1NjY2Nzc3ODg4OTk5YWE=")
	if err != nil {
		t.Fatal(err)
	}
	dual, err := Sign("msg_rot", 1798256500, nil, secret, alt)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify("msg_rot", 1798256500, nil, dual, alt); err != nil {
		t.Fatalf("dual rotation verify failed: %v", err)
	}
	if err := Verify("msg_rot", 1798256501, nil, dual, alt); err == nil {
		t.Fatal("expected verify failure on altered timestamp")
	}
}
