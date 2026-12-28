package access

import (
	"github.com/yuudi/mailslot/server/internal/model"
	"testing"
)

func TestAttachmentAvailabilityAndErrors(t *testing.T) {
	x := setup(t)
	x.set(Action{Kind: "allow"})
	m := x.put(model.Message{RemoteID: "one", Attachments: []model.Attachment{{Name: "file", RemoteID: "a"}, {Name: "reference", Reference: true, RemoteID: "b"}}})
	check := object{"id": m.ID, "attachment_id": m.Attachments[0].ID, "check_only": true}
	if v := x.call("get_attachment", check); v["available"] != true || len(v) != 1 {
		t.Fatal(v)
	}
	x.f.attachmentErr = model.ErrAttachmentUnavailable
	if v := x.call("get_attachment", check); v["available"] != false {
		t.Fatal(v)
	}
	check["attachment_id"] = m.Attachments[1].ID
	x.f.attachmentErr = nil
	if v := x.call("get_attachment", check); v["available"] != false {
		t.Fatal(v)
	}
	check["attachment_id"] = m.Attachments[0].ID
	check["limit"] = 1
	x.fail("get_attachment", check, "invalid_request")
	delete(check, "limit")
	x.set(Action{Kind: "partial", Fields: []string{"attachments"}})
	x.fail("get_attachment", check, "not_found")
	if x.f.refresh != 0 || x.f.downloads != 0 {
		t.Fatal(x.f)
	}
	x.set(Action{Kind: "allow"})
	args := object{"id": m.ID, "attachment_id": m.Attachments[0].ID}
	x.f.attachmentErr = model.ErrAttachmentTemporary
	x.fail("get_attachment", args, "attachment_temporarily_unavailable")
	x.f.attachmentErr = model.ErrAttachmentUnavailable
	x.fail("get_attachment", args, "attachment_unavailable")
	x.f.attachmentErr = nil
	args["offset"] = 5
	if v := x.call("get_attachment", args); v["total_length"] != float64(5) || v["data"] != "" || v["has_more"] != false {
		t.Fatal(v)
	}
	args["offset"] = 6
	x.fail("get_attachment", args, "invalid_request")
}
