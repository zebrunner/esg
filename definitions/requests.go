package definitions

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/zebrunner/esg/config"
)

const (
	IsReadyPath            ApiPath = "/refresh-complete"
	GetImagesPath          ApiPath = "/images"
	RefreshDefinitionsPath ApiPath = "/refresh-definitions"
)

type ApiPath string

func (p ApiPath) String() string {
	return string(p)
}

func (p ApiPath) StringUrl() string {
	return fmt.Sprintf("http://%s%s", config.Conf.DefinitionsConnectionString, p.String())
}

func IsTaskDefinitionRefreshDone() (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, IsReadyPath.StringUrl(), nil)
	if err != nil {
		return false, err
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}

	if res.StatusCode == http.StatusOK {
		return true, nil
	} else if res.StatusCode == http.StatusServiceUnavailable {
		return false, nil
	} else {
		return false, fmt.Errorf("wrong status code: %v", res.StatusCode)
	}
}

func ListImages() ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, GetImagesPath.StringUrl(), nil)
	if err != nil {
		return nil, err
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}

	resBody, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}

	return resBody, nil
}
