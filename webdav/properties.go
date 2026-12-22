package webdav

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"goCloudStorage/db"
	"io"
	"net/http"
	"os"
	"path"

	dav "golang.org/x/net/webdav"
)

var _ dav.DeadPropsHolder = (*file)(nil)

// encoding/xml accepts undefined prefixes. Check namespace declarations
// before handing the bounded property document to x/net's WebDAV decoder.
func propertyBody(w http.ResponseWriter, r *http.Request) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if len(body) == 0 {
		return nil
	}
	d := xml.NewDecoder(bytes.NewReader(body))
	prefixes := map[string]int{"xml": 1, "": 1}
	var scopes [][]string
	roots := 0
	for {
		token, err := d.RawToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			return os.ErrInvalid
		}
		switch t := token.(type) {
		case xml.StartElement:
			if len(scopes) == 0 {
				roots++
			}
			if len(scopes) >= 128 {
				return os.ErrInvalid
			}
			var declared []string
			for _, attr := range t.Attr {
				if attr.Name.Space == "xmlns" {
					if attr.Value == "" || attr.Name.Local == "xmlns" {
						return os.ErrInvalid
					}
					prefixes[attr.Name.Local]++
					declared = append(declared, attr.Name.Local)
				}
			}
			if prefixes[t.Name.Space] == 0 {
				return os.ErrInvalid
			}
			for _, attr := range t.Attr {
				if attr.Name.Space != "xmlns" && prefixes[attr.Name.Space] == 0 {
					return os.ErrInvalid
				}
			}
			scopes = append(scopes, declared)
		case xml.EndElement:
			if len(scopes) == 0 {
				return os.ErrInvalid
			}
			for _, p := range scopes[len(scopes)-1] {
				prefixes[p]--
			}
			scopes = scopes[:len(scopes)-1]
		case xml.Directive:
			return os.ErrInvalid
		case xml.CharData:
			if len(scopes) == 0 && len(bytes.TrimSpace(t)) != 0 {
				return os.ErrInvalid
			}
		}
	}
	if len(scopes) != 0 || roots != 1 {
		return os.ErrInvalid
	}
	return nil
}

func properties(data []byte) (map[xml.Name]dav.Property, error) {
	result := map[xml.Name]dav.Property{}
	if len(data) == 0 {
		return result, nil
	}
	var props []dav.Property
	if err := json.Unmarshal(data, &props); err != nil {
		return nil, err
	}
	for _, p := range props {
		result[p.XMLName] = p
	}
	return result, nil
}

// x/net leaves lockdiscovery unimplemented. Supply a live, read-only
// snapshot using the optional property interface, including inherited locks.
func (f *file) DeadProps() (map[xml.Name]dav.Property, error) {
	props, err := properties(f.meta.Properties)
	if err != nil {
		return nil, err
	}
	name := xml.Name{Space: "DAV:", Local: "lockdiscovery"}
	var value []byte
	for p := f.p; ; p = path.Dir(p) {
		for _, a := range f.fs.locks[p] {
			if p == f.p || !a.DepthZero {
				value = append(value, lockXML(f.fs.base, a)...)
			}
		}
		if p == "/" {
			break
		}
	}
	props[name] = dav.Property{XMLName: name, InnerXML: value}
	supported := xml.Name{Space: "DAV:", Local: "supportedlock"}
	props[supported] = dav.Property{XMLName: supported, InnerXML: []byte(`<D:lockentry xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry><D:lockentry xmlns:D="DAV:"><D:lockscope><D:shared/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry>`)}
	return props, nil
}

func (f *file) Patch(patches []dav.Proppatch) ([]dav.Propstat, error) {
	c := f.fs.change
	result := dav.Propstat{Status: http.StatusOK}
	c.Patch = func(previous []byte) ([]byte, error) {
		props, err := properties(previous)
		if err != nil {
			return nil, err
		}
		for _, patch := range patches {
			for _, p := range patch.Props {
				result.Props = append(result.Props, dav.Property{XMLName: p.XMLName})
				if patch.Remove {
					delete(props, p.XMLName)
				} else {
					props[p.XMLName] = p
				}
			}
		}
		list := make([]dav.Property, 0, len(props))
		for _, p := range props {
			list = append(list, p)
		}
		data, err := json.Marshal(list)
		if len(data) > 32768 {
			return nil, db.ErrLimit
		}
		return data, err
	}
	if err := f.fs.apply(f.ctx, c); err != nil {
		f.fs.patchErr = err
		return nil, err
	}
	return []dav.Propstat{result}, nil
}
