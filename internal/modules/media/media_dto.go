// Package media is the optional upload module: authenticated users upload images, which are
// stored by a Storage (the local disk by default) and served under /uploads with nosniff.
package media

// UploadResponse is the answer of a successful upload.
type UploadResponse struct {
	// URL is the public path of the stored file.
	URL string `json:"url" example:"/uploads/misc/3f8a7c1e-2b9d-4c55-9a7e-1d2c3b4a5f60.png"`
}
