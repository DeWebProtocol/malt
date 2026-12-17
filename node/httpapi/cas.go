package httpapi

const (
	CASPutBatchProfile = "cas.put-batch/v0alpha1"
	CASHasBatchProfile = "cas.has-batch/v0alpha1"
)

type CASPutBatchRequest struct {
	Profile string             `json:"profile"`
	Blocks  []CASPutBatchBlock `json:"blocks"`
}

type CASPutBatchBlock struct {
	Codec uint64 `json:"codec,omitempty"`
	Data  []byte `json:"data"`
}

type CASPutBatchResponse struct {
	Profile string              `json:"profile"`
	Results []CASPutBatchResult `json:"results"`
}

type CASPutBatchResult struct {
	CID    string `json:"cid"`
	Status string `json:"status"`
}

type CASHasBatchRequest struct {
	Profile string   `json:"profile"`
	CIDs    []string `json:"cids"`
}

type CASHasBatchResponse struct {
	Profile string              `json:"profile"`
	Results []CASHasBatchResult `json:"results"`
}

type CASHasBatchResult struct {
	CID     string `json:"cid"`
	Present bool   `json:"present"`
}
