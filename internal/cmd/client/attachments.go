package client

import (
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/attachment"
)

// Attachments reads the files named by `--attach [DELIVERY=]PATH` arguments
// and returns them in their wire form. The media type is left for the
// orchestrator to detect, so a file is typed the same way whichever client
// sent it.
func Attachments(args []string) ([]*v1.Attachment, error) {
	files, err := attachment.ReadArgs(args)
	if err != nil {
		return nil, err
	}
	out := make([]*v1.Attachment, 0, len(files))
	for _, f := range files {
		out = append(out, &v1.Attachment{
			Name:     f.Name,
			Data:     f.Data,
			Delivery: DeliveryToProto(f.Delivery),
		})
	}
	return out, nil
}

// DeliveryToProto converts an attachment delivery to its wire value.
func DeliveryToProto(d attachment.Delivery) v1.AttachmentDelivery {
	switch d {
	case attachment.DeliveryVM:
		return v1.AttachmentDelivery_ATTACHMENT_DELIVERY_VM
	case attachment.DeliveryPrompt:
		return v1.AttachmentDelivery_ATTACHMENT_DELIVERY_PROMPT
	case attachment.DeliveryBoth:
		return v1.AttachmentDelivery_ATTACHMENT_DELIVERY_BOTH
	default:
		return v1.AttachmentDelivery_ATTACHMENT_DELIVERY_UNSPECIFIED
	}
}
