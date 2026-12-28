package networking

import (
	"context"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	ec2sdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/golang/mock/gomock"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/services"
)

func Test_defaultPrefixListResolver_ResolveViaNameOrID(t *testing.T) {
	type describeManagedPrefixListsAsListCall struct {
		req  *ec2sdk.DescribeManagedPrefixListsInput
		resp []ec2types.ManagedPrefixList
		err  error
	}
	type args struct {
		nameOrIDs       []string
		describePLCalls []describeManagedPrefixListsAsListCall
	}
	describeByName := func(names ...string) *ec2sdk.DescribeManagedPrefixListsInput {
		return &ec2sdk.DescribeManagedPrefixListsInput{
			Filters: []ec2types.Filter{
				{
					Name:   awssdk.String("prefix-list-name"),
					Values: names,
				},
			},
		}
	}
	tests := []struct {
		name    string
		args    args
		want    []string
		wantErr error
	}{
		{
			name: "empty input",
		},
		{
			name: "prefix list ids",
			args: args{
				nameOrIDs: []string{
					"pl-xx1",
					"pl-xx2",
				},
			},
			want: []string{
				"pl-xx1",
				"pl-xx2",
			},
		},
		{
			name: "prefix list names",
			args: args{
				nameOrIDs: []string{
					"prefix list one",
					"prefix list two",
				},
				describePLCalls: []describeManagedPrefixListsAsListCall{
					{
						req: describeByName("prefix list one", "prefix list two"),
						resp: []ec2types.ManagedPrefixList{
							{
								PrefixListId:   awssdk.String("pl-0912f63b"),
								PrefixListName: awssdk.String("prefix list one"),
							},
							{
								PrefixListId:   awssdk.String("pl-08982de7"),
								PrefixListName: awssdk.String("prefix list two"),
							},
						},
					},
				},
			},
			want: []string{
				"pl-08982de7",
				"pl-0912f63b",
			},
		},
		{
			name: "single name multiple ids",
			args: args{
				nameOrIDs: []string{
					"prefix list one",
				},
				describePLCalls: []describeManagedPrefixListsAsListCall{
					{
						req: describeByName("prefix list one"),
						resp: []ec2types.ManagedPrefixList{
							{
								PrefixListId:   awssdk.String("pl-id1"),
								PrefixListName: awssdk.String("prefix list one"),
							},
							{
								PrefixListId:   awssdk.String("pl-id2"),
								PrefixListName: awssdk.String("prefix list one"),
							},
						},
					},
				},
			},
			want: []string{
				"pl-id1",
				"pl-id2",
			},
		},
		{
			name: "mixed prefix list name and id",
			args: args{
				nameOrIDs: []string{
					"prefix list one",
					"pl-id1",
				},
				describePLCalls: []describeManagedPrefixListsAsListCall{
					{
						req: describeByName("prefix list one"),
						resp: []ec2types.ManagedPrefixList{
							{
								PrefixListId:   awssdk.String("pl-0912f63b"),
								PrefixListName: awssdk.String("prefix list one"),
							},
						},
					},
				},
			},
			want: []string{
				"pl-id1",
				"pl-0912f63b",
			},
		},
		{
			name: "name resolves to id already specified",
			args: args{
				nameOrIDs: []string{
					"pl-id1",
					"prefix list one",
				},
				describePLCalls: []describeManagedPrefixListsAsListCall{
					{
						req: describeByName("prefix list one"),
						resp: []ec2types.ManagedPrefixList{
							{
								PrefixListId:   awssdk.String("pl-id1"),
								PrefixListName: awssdk.String("prefix list one"),
							},
						},
					},
				},
			},
			want: []string{
				"pl-id1",
			},
		},
		{
			name: "describe by name returns error",
			args: args{
				nameOrIDs: []string{
					"prefix list name",
				},
				describePLCalls: []describeManagedPrefixListsAsListCall{
					{
						req: describeByName("prefix list name"),
						err: &smithy.GenericAPIError{Code: "Describe.Error", Message: "unable to describe prefix lists"},
					},
				},
			},
			wantErr: errors.New("couldn't find all prefix lists: api error Describe.Error: unable to describe prefix lists"),
		},
		{
			name: "unable to resolve prefix lists by name",
			args: args{
				nameOrIDs: []string{
					"prefix list one",
					"prefix list two",
				},
				describePLCalls: []describeManagedPrefixListsAsListCall{
					{
						req: describeByName("prefix list one", "prefix list two"),
						resp: []ec2types.ManagedPrefixList{
							{
								PrefixListId:   awssdk.String("pl-0912f63b"),
								PrefixListName: awssdk.String("prefix list one"),
							},
						},
					},
				},
			},
			wantErr: errors.New("couldn't find all prefix lists: requested names [prefix list one, prefix list two] but found [prefix list one]"),
		},
		{
			name: "duplicate prefix list ids without names",
			args: args{
				nameOrIDs: []string{
					"pl-id1",
					"pl-id1",
				},
			},
			want: []string{
				"pl-id1",
			},
		},
		{
			name: "prefix list names with literal wildcards and backslash",
			args: args{
				nameOrIDs: []string{
					"office*",
					"office?",
					`office\prod`,
				},
				describePLCalls: []describeManagedPrefixListsAsListCall{
					{
						req: describeByName(`office\*`, `office\?`, `office\\prod`),
						resp: []ec2types.ManagedPrefixList{
							{
								PrefixListId:   awssdk.String("pl-id1"),
								PrefixListName: awssdk.String("office*"),
							},
							{
								PrefixListId:   awssdk.String("pl-id2"),
								PrefixListName: awssdk.String("office?"),
							},
							{
								PrefixListId:   awssdk.String("pl-id3"),
								PrefixListName: awssdk.String(`office\prod`),
							},
						},
					},
				},
			},
			want: []string{
				"pl-id1",
				"pl-id2",
				"pl-id3",
			},
		},
		{
			name: "unexpected prefix list name returned with same count",
			args: args{
				nameOrIDs: []string{
					"office*",
				},
				describePLCalls: []describeManagedPrefixListsAsListCall{
					{
						req: describeByName(`office\*`),
						resp: []ec2types.ManagedPrefixList{
							{
								PrefixListId:   awssdk.String("pl-id1"),
								PrefixListName: awssdk.String("office-prod"),
							},
						},
					},
				},
			},
			wantErr: errors.New("couldn't find all prefix lists: requested names [office*] but found []"),
		},
		{
			name: "missing prefix list name with unexpected name returned",
			args: args{
				nameOrIDs: []string{
					"prefix list one",
					"prefix list two",
				},
				describePLCalls: []describeManagedPrefixListsAsListCall{
					{
						req: describeByName("prefix list one", "prefix list two"),
						resp: []ec2types.ManagedPrefixList{
							{
								PrefixListId:   awssdk.String("pl-id1"),
								PrefixListName: awssdk.String("prefix list one"),
							},
							{
								PrefixListId:   awssdk.String("pl-id3"),
								PrefixListName: awssdk.String("prefix list three"),
							},
						},
					},
				},
			},
			wantErr: errors.New("couldn't find all prefix lists: requested names [prefix list one, prefix list two] but found [prefix list one]"),
		},
		{
			name: "multiple ids for same exact prefix list name with unexpected name returned",
			args: args{
				nameOrIDs: []string{
					"prefix list one",
				},
				describePLCalls: []describeManagedPrefixListsAsListCall{
					{
						req: describeByName("prefix list one"),
						resp: []ec2types.ManagedPrefixList{
							{
								PrefixListId:   awssdk.String("pl-id1"),
								PrefixListName: awssdk.String("prefix list one"),
							},
							{
								PrefixListId:   awssdk.String("pl-id2"),
								PrefixListName: awssdk.String("prefix list one"),
							},
							{
								PrefixListId:   awssdk.String("pl-id3"),
								PrefixListName: awssdk.String("prefix list other"),
							},
						},
					},
				},
			},
			want: []string{
				"pl-id1",
				"pl-id2",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			ec2Client := services.NewMockEC2(ctrl)
			for _, call := range tt.args.describePLCalls {
				ec2Client.EXPECT().DescribeManagedPrefixListsAsList(context.Background(), call.req).Return(call.resp, call.err)
			}
			r := NewDefaultPrefixListResolver(ec2Client)
			got, err := r.ResolveViaNameOrID(context.Background(), tt.args.nameOrIDs)
			if tt.wantErr != nil {
				assert.EqualError(t, err, tt.wantErr.Error())
			} else {
				assert.NoError(t, err)
				assert.ElementsMatch(t, tt.want, got)
			}
		})
	}
}
