package compose

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Prefix of the tags that keep the images of releases on a host. No public registry
// can have a .local domain.
const releaseTagPrefix = "deeplo.local/"

// Compose file added to a deploy that pins images.
const pinsFile = ".deeplo-images.yml"

var reImageName = regexp.MustCompile(`[^a-z0-9]+`)

// Docker's limit for the part of an image name after the colon.
const maxTagLength = 128

// Returns the tag that keeps the image of a service in a release.
func ReleaseTag(project, releaseID, service string) string {
	name := strings.Trim(reImageName.ReplaceAllString(strings.ToLower(project), "-"), "-")
	if name == "" {
		name = "project"
	}
	tag := releaseID + "-" + service
	if len(tag) > maxTagLength {
		sum := sha256.Sum256([]byte(service))
		suffix := "-" + hex.EncodeToString(sum[:6])
		tag = tag[:maxTagLength-len(suffix)] + suffix
	}
	return releaseTagPrefix + name + ":" + tag
}

// The image a container was created from.
type ContainerSource struct {
	Container string
	Service   string
	ImageID   string
	Reference string // image name with its tag, or a digest
}

// Lists the image of every container of the project, stopped ones included.
func (executor *Executor) ContainerSources(ctx context.Context) ([]ContainerSource, error) {
	format := `{{.Name}}|{{index .Config.Labels "com.docker.compose.service"}}|{{.Image}}|{{.Config.Image}}`
	script := fmt.Sprintf(`ids=$(docker ps --all --quiet --filter %s --filter %s) || exit 1
[ -z "$ids" ] || docker inspect --format %s $ids`,
		shellQuote("label=com.docker.compose.project="+executor.project),
		shellQuote("label=com.docker.compose.oneoff=False"), shellQuote(format))
	stdout, stderr, err := executor.connection.Run(ctx, "sh -c "+shellQuote(script))
	if err != nil {
		return nil, fmt.Errorf("inspect containers: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}
	var sources []ContainerSource
	for line := range strings.Lines(stdout) {
		fields := strings.Split(strings.TrimSpace(line), "|")
		if len(fields) != 4 {
			continue
		}
		sources = append(sources, ContainerSource{
			Container: strings.TrimPrefix(fields[0], "/"),
			Service:   fields[1],
			ImageID:   fields[2],
			Reference: familiarReference(fields[3]),
		})
	}
	return sources, nil
}

// Returns an image name the way Docker lists it. Docker drops the tag of a name that
// has a digest.
func familiarReference(reference string) string {
	if strings.HasPrefix(reference, "sha256:") {
		return reference
	}
	for _, prefix := range []string{"docker.io/", "index.docker.io/"} {
		if short, ok := strings.CutPrefix(reference, prefix); ok {
			reference = short
			break
		}
	}
	reference = strings.TrimPrefix(reference, "library/")
	if name, digest, ok := strings.Cut(reference, "@"); ok {
		return repository(name) + "@" + digest
	}
	if repository(reference) == reference {
		reference += ":latest"
	}
	return reference
}

// Returns an image name without its tag and digest.
func repository(reference string) string {
	name, _, _ := strings.Cut(reference, "@")
	if colon := strings.LastIndex(name, ":"); colon > strings.LastIndex(name, "/") {
		name = name[:colon]
	}
	return name
}

// Exits with an error when Docker does not answer, so that a failed inspect after it
// means that the image is not there.
const checkDocker = "docker image ls --quiet >/dev/null || exit 1"

// Tags image IDs, keyed by tag. Returns the tags whose image is not on the host.
func (executor *Executor) TagImages(ctx context.Context, images map[string]string) ([]string, error) {
	if len(images) == 0 {
		return nil, nil
	}
	script := checkDocker + `
tag() {
	if docker image inspect "$1" >/dev/null 2>&1; then docker tag "$1" "$2" || exit 1; else printf '%s\n' "$2"; fi
}
`
	for _, tag := range slices.Sorted(maps.Keys(images)) {
		script += fmt.Sprintf("tag %s %s\n", shellQuote(images[tag]), shellQuote(tag))
	}
	stdout, stderr, err := executor.connection.Run(ctx, "sh -c "+shellQuote(script))
	if err != nil {
		return nil, fmt.Errorf("tag images: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}
	return strings.Fields(stdout), nil
}

type ImageRemoval string

const (
	ImageRemoved ImageRemoval = "removed"
	// The image is gone already.
	ImageGone ImageRemoval = "gone"
	// The image has a name that deeplo does not know.
	ImageKept ImageRemoval = "kept"
	// Another release needs the image.
	ImageShared ImageRemoval = "shared"
	// A container or another image uses the image.
	ImageInUse ImageRemoval = "in-use"
)

// Removes an image when no container uses it and references and tags are its only
// names. The release tags in tags also go when another name keeps the image.
func (executor *Executor) RemoveImage(ctx context.Context, id string, references, tags []string) (ImageRemoval, error) {
	names := slices.Concat(references, tags)
	for _, name := range slices.Clone(names) {
		if !strings.HasPrefix(name, "sha256:") {
			// Docker also lists the digest of an image under its repository.
			names = append(names, repository(name)+"@")
		}
	}
	// A name can move to another image at any time, so each one is checked again right
	// before its removal.
	script := fmt.Sprintf(`id=%s; own=%s; tags=%s
%s
names=$(docker image inspect --format '{{range .RepoTags}}{{println .}}{{end}}{{range .RepoDigests}}{{println .}}{{end}}' "$id" 2>/dev/null) || { echo gone; exit 0; }
has() { printf '%%s\n' "$1" | grep -Fxq -e "$2"; }
untag() {
	[ "$(docker image inspect --format '{{.Id}}' "$1" 2>/dev/null)" = "$id" ] || return 0
	docker rmi "$1" >/dev/null
}
kept=
for name in $names; do
	case $name in *@*) key=${name%%%%@*}@ ;; *) key=$name ;; esac
	has "$own" "$key" && continue
	case $name in %s*) kept=shared; break ;; *) kept=kept ;; esac
done
if [ -n "$kept" ]; then
	for name in $names; do
		if has "$tags" "$name"; then untag "$name" || exit 1; fi
	done
	echo "$kept"; exit 0
fi
users=$(docker ps --all --quiet --filter "ancestor=$id") || exit 1
if [ -n "$users" ]; then echo in-use; exit 0; fi
for name in $names; do untag "$name" || exit 1; done
if docker image inspect "$id" >/dev/null 2>&1; then docker rmi "$id" >/dev/null 2>&1 || { echo in-use; exit 0; }; fi
echo removed`,
		shellQuote(id), shellQuote(strings.Join(names, "\n")), shellQuote(strings.Join(tags, "\n")), checkDocker, releaseTagPrefix)
	stdout, stderr, err := executor.connection.Run(ctx, "sh -c "+shellQuote(script))
	if err != nil {
		return "", fmt.Errorf("remove image %s: %w (stderr: %s)", id, err, strings.TrimSpace(stderr))
	}
	return ImageRemoval(strings.TrimSpace(stdout)), nil
}

// Uploads a compose file to dir that runs each service from its pinned image, without
// pulling or building.
func (executor *Executor) uploadPins(ctx context.Context, dir string, pins map[string]string) error {
	type service struct {
		Image      string `json:"image"`
		PullPolicy string `json:"pull_policy"`
	}
	services := make(map[string]service, len(pins))
	for name, image := range pins {
		services[name] = service{Image: image, PullPolicy: "never"}
	}
	// Compose reads JSON as YAML.
	content, err := json.Marshal(map[string]any{"services": services})
	if err != nil {
		return err
	}
	file, err := os.CreateTemp("", "deeplo-images-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name()) //nolint:errcheck
	_, err = file.Write(content)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return executor.connection.Upload(ctx, file.Name(), path.Join(dir, pinsFile))
}

// Lists the services without a pinned image: those that would start, and those that
// have no replicas. A service that a provider runs has no image.
func unpinnedServices(model *composeModel, pins map[string]string) (missing, idle []string) {
	for name, service := range model.Services {
		_, pinned := pins[name]
		switch {
		case pinned, len(service.Provider) > 0:
		case service.replicas() > 0:
			missing = append(missing, name)
		default:
			idle = append(idle, name)
		}
	}
	slices.Sort(missing)
	return missing, idle
}

// Returns pins with an image on the host for each idle service, since Compose pulls or
// builds the image of a service even when it has no replicas.
func pinIdleServices(pins map[string]string, idle []string) map[string]string {
	pins = maps.Clone(pins)
	placeholder := pins[slices.Min(slices.Collect(maps.Keys(pins)))]
	for _, name := range idle {
		pins[name] = placeholder
	}
	return pins
}
