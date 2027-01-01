package media

import (
	"errors"
	"testing"
)

func TestCaptionsReviseProvisionalSegmentsWithoutInventingSpeech(t *testing.T) {
	row := map[string]interface{}{"result": map[string]interface{}{"segments": []interface{}{map[string]interface{}{"sequence": 0, "revision": 0, "state": "provisional", "final": false}}, "revision": 1}}
	attrs := finishCaption(row, map[string]interface{}{"text": "hello", "final": true}, nil)
	if attrs["state"] != "pending" || attrs["caption_ready"] != true {
		t.Fatalf("continuation not requested: %+v", attrs)
	}
	result := attrs["result"].(map[string]interface{})
	segment := result["segments"].([]interface{})[0].(map[string]interface{})
	if segment["text"] != "hello" || segment["revision"] != 1 || segment["sequence"].(float64) != 0 || segment["final"] != true {
		t.Fatalf("invalid final revision: %+v", segment)
	}
	failed := finishCaption(row, nil, errors.New("model unavailable"))
	if failed["state"] != "failed" || failed["caption_ready"] != false {
		t.Fatal("provider failure retried live inference indefinitely")
	}
	ended := endCaptions(row, "cancelled")
	gap := ended["segments"].([]interface{})[0].(map[string]interface{})
	if gap["state"] != "gap" || gap["text"] != nil || gap["revision"] != 1 {
		t.Fatalf("cancelled capture invented output: %+v", gap)
	}
}
