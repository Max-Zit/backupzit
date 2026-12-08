package backend

import "context"

// SaveRaw writes name as it is, without a temporary file: a test plants
// what a cut-off writer leaves.
func (s *SFTP) SaveRaw(_ context.Context, name string, data []byte) error {
	f, err := s.client.Create(s.p(name))
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
