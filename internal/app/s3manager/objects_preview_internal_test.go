package s3manager

import (
	"testing"

	"github.com/matryer/is"
)

func TestIsImage(t *testing.T) {
	is := is.New(t)

	is.True(isImage("a/b.PNG"))
	is.True(isImage("logo.svg"))
	is.True(!isImage("clip.webm"))
	is.True(!isImage("notes.txt"))
	is.True(!isImage("folder/"))
}
