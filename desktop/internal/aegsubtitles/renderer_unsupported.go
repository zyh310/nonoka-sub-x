//go:build !windows || !amd64

package aegsubtitles

import "errors"

type rendererHost struct{}

func (*rendererHost) open(_ string, _ string) (subtitleRenderer, error) {
	return nil, errors.New("固定 VSFilterMod 字幕渲染仅支持 Windows AMD64")
}

func (*rendererHost) close() {}
