package discovery

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util/statefolder"
)

const (
	// rememberedFile has the version of the format in its name, so that an Olla with another one
	// neither reads nor changes it.
	rememberedFile = "hosts-v1.json"
	// damagedFile is where one that cannot be understood goes, for somebody to look at.
	damagedFile = "hosts-v1.damaged.json"
	// maxRememberedSize is far more than the lists of many hosts take.
	maxRememberedSize = 16 << 20
)

// rememberedHost is what an endpoint last listed. There is no address in the file.
type rememberedHost struct {
	Seen      time.Time               `json:"seen"`
	Name      string                  `json:"name"`
	At        string                  `json:"at"`
	Models    []rememberedModel       `json:"models"`
	Installed []domain.InstalledModel `json:"installed,omitempty"`
}

type rememberedModel struct {
	*domain.ModelInfo
	// Quant and Context are what the host last said of the model. They are for display only,
	// since the host may say something else by the time it is asked again, and are left out
	// when it says nothing. Neither name is used by domain.ModelInfo, so neither hides one of
	// its own.
	Quant    string `json:"quant,omitempty"`
	Context  int64  `json:"context,omitempty"`
	NameOnly bool   `json:"name_only,omitempty"`
}

// Remembered keeps in a file what every endpoint last listed, so that the models of one that is
// off are known after a start too. A request for such a model is then told to come back,
// and not that there is no such model, after which programs give up.
type Remembered struct {
	lock *statefolder.Lock
	path string
	// theirs is what another Olla had written when this one got the file, by name and mark. It
	// counts for endpoints that have said nothing in this run.
	theirs map[string]rememberedHost
	saved  []byte
	// readOnly is set if the file could not be read: this run does not know what is in it.
	readOnly bool
	// inUse is set while another Olla writes the file, which has to be read again after that.
	inUse   bool
	damaged bool
}

// NewRemembered takes the lock of the folder for the file, which is made when it is needed.
func NewRemembered(lock *statefolder.Lock) *Remembered {
	return &Remembered{lock: lock, path: filepath.Join(lock.Path(), rememberedFile)}
}

// addressMark tells whether the endpoint is where it was, and no more than that: so many
// addresses have the same mark that none can be worked out from it.
func addressMark(endpoint *domain.Endpoint) string {
	sum := sha256.Sum256([]byte(endpoint.Name + "\x00" + oneSpelling(endpoint.URLString)))
	return hex.EncodeToString(sum[:2])
}

// oneSpelling is the same for addresses that differ only in how they are written.
func oneSpelling(address string) string {
	address = strings.ToLower(address)
	if parsed, err := url.Parse(address); err == nil {
		if port := parsed.Port(); port == "80" && parsed.Scheme == "http" || port == "443" && parsed.Scheme == "https" {
			parsed.Host = strings.TrimSuffix(parsed.Host, ":"+port)
			address = parsed.String()
		}
	}
	return strings.TrimRight(address, "/")
}

func (h *rememberedHost) key() string { return h.Name + "\x00" + h.At }

// Restore gives endpoints that have not been asked yet what they had, as far as their present
// settings let it through. One at another address may be another machine, and gets nothing. The
// error is statefolder.ErrInUse if all went well, but another Olla writes the file.
func (r *Remembered) Restore(ctx context.Context, s *ModelDiscoveryService, endpoints []*domain.Endpoint) error {
	held := r.lock.Hold(r) // any other error is met again when something is to be saved
	r.inUse = errors.Is(held, statefolder.ErrInUse)
	hosts, err := r.read()
	if err != nil {
		return err
	}
	var failed error
	for _, endpoint := range endpoints {
		i := slices.IndexFunc(hosts, func(h rememberedHost) bool { return h.Name == endpoint.Name && h.At == addressMark(endpoint) })
		if i < 0 || endpoint.Availability == nil {
			continue
		}
		host := &hosts[i]
		models := make([]*domain.ModelInfo, 0, len(host.Models))
		var namesOnly []string
		shown := make([]domain.ShownModel, 0, len(host.Models))
		for _, model := range host.Models {
			if model.ModelInfo == nil || model.Name == "" {
				continue
			}
			model.ModelInfo.NameOnly = model.NameOnly && endpoint.Peer
			if model.ModelInfo.NameOnly {
				namesOnly = append(namesOnly, model.Name)
			}
			shown = append(shown, domain.ShownModel{Name: model.Name, Quant: model.Quant, Context: model.Context})
			models = append(models, model.ModelInfo)
		}
		endpoint.Availability.Remember(host.Seen)
		endpoint.Availability.RememberShown(shown)
		if len(host.Installed) > 0 && endpoint.LoadedModelsFormat == domain.LoadedModelsSaguaro {
			endpoint.Availability.SetInstalled(host.Installed)
		}
		if endpoint.Peer {
			endpoint.Availability.SetTaskNames(namesOnly)
		}
		failed = errors.Join(failed, s.registerFiltered(ctx, endpoint, func() []*domain.ModelInfo { return models }))
	}
	if failed == nil && r.inUse {
		return held
	}
	return failed
}

// Close lets another Olla write the file.
func (r *Remembered) Close() { r.lock.Release(r) }

func (r *Remembered) read() (hosts []rememberedHost, err error) {
	file, err := os.Open(r.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		r.readOnly = true
		return nil, withoutPath(err)
	}
	defer func() { _ = file.Close() }()
	text, err := io.ReadAll(io.LimitReader(file, maxRememberedSize))
	if err != nil {
		r.readOnly = true
		return nil, withoutPath(err)
	}
	if err := json.Unmarshal(text, &hosts); err != nil {
		r.damaged = true
		return nil, errors.New("the file is damaged")
	}
	r.saved = text
	return hosts, nil
}

// Save writes what the endpoints list now, if that has changed. One that is no longer
// configured is not among them, and so is forgotten.
func (r *Remembered) Save(s *ModelDiscoveryService, endpoints []*domain.Endpoint) error {
	if r.inUse {
		if err := r.takeOver(); err != nil {
			if errors.Is(err, statefolder.ErrInUse) {
				return nil // that has been said
			}
			return withoutPath(err)
		}
	}
	if r.readOnly {
		return nil // said when it was read
	}
	hosts := make([]rememberedHost, 0, len(endpoints))
	for _, endpoint := range endpoints {
		host, ok := s.toRemember(endpoint)
		if theirs, known := r.theirs[host.key()]; known {
			if ok && endpoint.Availability.RememberedFrom().IsZero() {
				delete(r.theirs, host.key()) // it has said itself what it has
			} else {
				host, ok = theirs, true
			}
		}
		if ok {
			hosts = append(hosts, host)
		}
	}
	slices.SortFunc(hosts, func(x, y rememberedHost) int { return strings.Compare(x.Name, y.Name) })
	text, err := json.Marshal(hosts)
	if err != nil {
		return err
	}
	if bytes.Equal(text, r.saved) || len(hosts) == 0 && r.saved == nil {
		return nil
	}
	if err := r.lock.Hold(r); err != nil {
		r.inUse = errors.Is(err, statefolder.ErrInUse)
		return withoutPath(err)
	}
	if r.damaged {
		if err := os.Rename(r.path, filepath.Join(r.lock.Path(), damagedFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return withoutPath(err)
		}
		r.damaged = false
	}
	if err := replaceFile(r.path, text); err != nil {
		return withoutPath(err)
	}
	r.saved = text
	return nil
}

// takeOver gets the file once no other Olla uses it, with what that one has written.
func (r *Remembered) takeOver() error {
	if err := r.lock.Hold(r); err != nil {
		return err
	}
	hosts, err := r.read()
	r.inUse = false
	if err != nil && !r.damaged {
		return err
	}
	r.theirs = make(map[string]rememberedHost, len(hosts))
	for i := range hosts {
		r.theirs[hosts[i].key()] = hosts[i]
	}
	return nil
}

func (s *ModelDiscoveryService) toRemember(endpoint *domain.Endpoint) (rememberedHost, bool) {
	said := endpoint.Availability
	if said == nil {
		return rememberedHost{}, false
	}
	// What the filter keeps away as well, since that may be another one at the next start.
	listed := slices.Concat(s.lastListed(endpoint), said.KeptAway())
	host := rememberedHost{Name: endpoint.Name, At: addressMark(endpoint), Seen: said.RememberedFrom(), Models: make([]rememberedModel, 0, len(listed))}
	if host.Seen.IsZero() {
		// To the day, or the file would change with every look at a host.
		host.Seen = time.Now().UTC().Truncate(24 * time.Hour)
	}
	for _, model := range listed {
		known := *model
		known.LastSeen = time.Time{}
		// What the host says now, or what it said before this Olla was started, so that the
		// model is still shown as it was while the host is off.
		host.Models = append(host.Models, rememberedModel{
			ModelInfo: &known, NameOnly: model.NameOnly,
			Quant: said.ShownQuant(model.Name), Context: said.ShownContext(model.Name),
		})
	}
	slices.SortStableFunc(host.Models, func(x, y rememberedModel) int { return strings.Compare(x.Name, y.Name) })
	host.Installed = said.InstalledToRemember()
	return host, len(host.Models) > 0
}

// replaceFile leaves either the old file or the whole new one, whenever it is interrupted.
func replaceFile(path string, text []byte) error {
	folder := filepath.Dir(path)
	temp, err := os.CreateTemp(folder, rememberedFile+".*.tmp") // readable only for its owner
	if err != nil {
		return err
	}
	_, err = temp.Write(text)
	if err = errors.Join(err, temp.Sync(), temp.Close()); err == nil {
		err = os.Rename(temp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(temp.Name())
		return err
	}
	statefolder.Sync(folder)
	return nil
}

// withoutPath says what is wrong, but not where.
func withoutPath(err error) error {
	if path, ok := errors.AsType[*fs.PathError](err); ok {
		return fmt.Errorf("%s: %w", path.Op, path.Err)
	}
	if link, ok := errors.AsType[*os.LinkError](err); ok {
		return fmt.Errorf("%s: %w", link.Op, link.Err)
	}
	return err
}
