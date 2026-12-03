package mailcontent

const AttachmentMetadataVersion = 2

type Attachment struct {
	ID          string  `json:"id"`
	Part        string  `json:"part"`
	Filename    string  `json:"filename"`
	ContentType string  `json:"contentType"`
	Size        *uint32 `json:"size"`
	Encoding    string  `json:"encoding,omitempty"`
}

type Content struct {
	HTMLPolicyVersion         int          `json:"htmlPolicyVersion"`
	AttachmentMetadataVersion int          `json:"attachmentMetadataVersion"`
	Subject                   string       `json:"subject"`
	From                      []Address    `json:"from"`
	To                        []Address    `json:"to"`
	CC                        []Address    `json:"cc"`
	Preview                   string       `json:"preview"`
	Text                      string       `json:"text"`
	HTML                      *string      `json:"html"`
	Attachments               []Attachment `json:"attachments"`
	Classification
}

func (c Content) ClassificationInput() ClassificationInput {
	return ClassificationInput{c.To, c.CC, c.Text, c.HTML}
}
