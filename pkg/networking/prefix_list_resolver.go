package networking

import (
	"context"
	"strings"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	ec2sdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/pkg/errors"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/algorithm"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/services"
)

const prefixListIDPrefix = "pl-"

// PrefixListResolver is responsible for resolving the managed prefix lists from the names or IDs
type PrefixListResolver interface {
	// ResolveViaNameOrID resolves managed prefix lists from the prefix list names or the IDs.
	// Names are matched against the prefix list name, and IDs are returned as is.
	ResolveViaNameOrID(ctx context.Context, plNameOrIDs []string) ([]string, error)
}

// NewDefaultPrefixListResolver constructs new defaultPrefixListResolver.
func NewDefaultPrefixListResolver(ec2Client services.EC2) *defaultPrefixListResolver {
	return &defaultPrefixListResolver{
		ec2Client: ec2Client,
	}
}

var _ PrefixListResolver = &defaultPrefixListResolver{}

// default implementation for PrefixListResolver
type defaultPrefixListResolver struct {
	ec2Client services.EC2
}

func (r *defaultPrefixListResolver) ResolveViaNameOrID(ctx context.Context, plNameOrIDs []string) ([]string, error) {
	plIDs, plNames := r.splitIntoPrefixListNameAndIDs(plNameOrIDs)

	if len(plNames) == 0 {
		return algorithm.RemoveSliceDuplicates(plIDs), nil
	}

	resolvedIDs, err := r.resolveViaPrefixListName(ctx, plNames)
	if err != nil {
		return nil, errors.Errorf("couldn't find all prefix lists: %s", err.Error())
	}

	return algorithm.RemoveSliceDuplicates(append(plIDs, resolvedIDs...)), nil
}

func (r *defaultPrefixListResolver) resolveViaPrefixListName(ctx context.Context, plNames []string) ([]string, error) {
	plNames = algorithm.RemoveSliceDuplicates(plNames)

	req := &ec2sdk.DescribeManagedPrefixListsInput{
		Filters: []ec2types.Filter{
			{
				Name:   awssdk.String("prefix-list-name"),
				Values: escapeFilterValues(plNames),
			},
		},
	}

	pls, err := r.ec2Client.DescribeManagedPrefixListsAsList(ctx, req)
	if err != nil {
		return nil, err
	}

	requestedPLNames := make(map[string]struct{}, len(plNames))
	for _, name := range plNames {
		requestedPLNames[name] = struct{}{}
	}

	foundPLNames := make(map[string]struct{}, len(plNames))
	resolvedPLIDs := make([]string, 0, len(pls))
	for _, pl := range pls {
		name := awssdk.ToString(pl.PrefixListName)
		id := awssdk.ToString(pl.PrefixListId)
		if _, ok := requestedPLNames[name]; !ok || id == "" {
			continue
		}
		foundPLNames[name] = struct{}{}
		resolvedPLIDs = append(resolvedPLIDs, id)
	}

	if len(foundPLNames) != len(plNames) {
		foundNames := make([]string, 0, len(foundPLNames))
		for _, name := range plNames {
			if _, ok := foundPLNames[name]; ok {
				foundNames = append(foundNames, name)
			}
		}
		return nil, errors.Errorf("requested names [%s] but found [%s]", strings.Join(plNames, ", "), strings.Join(foundNames, ", "))
	}

	return resolvedPLIDs, nil
}

func escapeFilterValues(values []string) []string {
	replacer := strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`)
	result := make([]string, 0, len(values))
	for _, v := range values {
		result = append(result, replacer.Replace(v))
	}
	return result
}

func (r *defaultPrefixListResolver) splitIntoPrefixListNameAndIDs(plNameOrIDs []string) ([]string, []string) {
	var plIDs []string
	var plNames []string
	for _, nameOrID := range plNameOrIDs {
		if strings.HasPrefix(nameOrID, prefixListIDPrefix) {
			plIDs = append(plIDs, nameOrID)
		} else {
			plNames = append(plNames, nameOrID)
		}
	}
	return plIDs, plNames
}
