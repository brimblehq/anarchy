package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/client"
	"github.com/brimblehq/anarchy/internal/ui"
	"github.com/spf13/cobra"
)

const (
	loadBalancerPoll        = 3 * time.Second
	loadBalancerPaymentWait = 30 * time.Minute
	loadBalancerCreateWait  = 30 * time.Minute
	loadBalancerConnectWait = 10 * time.Minute
)

var errStillWorking = errors.New("this is taking longer than usual")

type loadBalancerFlags struct {
	size      string
	service   string
	namespace string
	yes       bool
}

type listedLoadBalancer struct {
	client.LoadBalancer
	Service string `json:"service"`
}

func newClusterLoadBalancerCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "load-balancer",
		Aliases: []string{"lb", "load-balancers"},
		Short:   "Give your apps a public IP with a load balancer",
		Long: `Add load balancers to a cluster and connect your apps to them.

A load balancer is a separate machine that only your cluster uses. It gives one
Service a public IP, and you pay for it by the month.`,
	}
	cmd.AddCommand(newLoadBalancerListCmd(), newLoadBalancerAddCmd(), newLoadBalancerConnectCmd(), newLoadBalancerDeleteCmd())
	return cmd
}

func newLoadBalancerListCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "list [cluster]",
		Aliases:           []string{"ls"},
		Short:             "List a cluster's load balancers and the Services that use them",
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeClusterArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			clusterID, err := pickCluster(cmd.Context(), argOr(args, 0))
			if err != nil {
				return err
			}
			loadBalancers, err := loadLoadBalancers(cmd.Context(), clusterID)
			if err != nil {
				return err
			}
			if jsonOutput() {
				return printResult(loadBalancers)
			}
			if len(loadBalancers) == 0 {
				ui.Info("No load balancers yet")
				ui.Hint("Add one with `brimble cluster lb add`")
				return nil
			}
			ui.Table([]string{"ADDRESS", "STATUS", "SIZE", "SERVICE", "PRICE", "CREATED", "ID"}, loadBalancerRows(loadBalancers))
			return nil
		},
	}
}

func newLoadBalancerAddCmd() *cobra.Command {
	var flags loadBalancerFlags
	cmd := &cobra.Command{
		Use:   "add [cluster]",
		Short: "Buy a load balancer and connect a Service to it",
		Long: `Buy a load balancer and, with --service, connect a Service to it.

You see the monthly price and confirm it first. The first month is paid right
away with your workspace's payment method. The Service keeps its ports.

Leave out --size to choose from a list.`,
		Example: `  brimble cluster lb add my-cluster --service web
  brimble cluster lb add my-cluster --service web --namespace shop --size small
  brimble cluster lb add my-cluster --size medium-8gb --yes`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeClusterArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			clusterID, err := pickCluster(cmd.Context(), argOr(args, 0))
			if err != nil {
				return err
			}
			return addLoadBalancer(cmd.Context(), clusterID, flags)
		},
	}
	cmd.Flags().StringVar(&flags.size, "size", "", "small, medium, large, or an exact size such as medium-8gb")
	cmd.Flags().StringVar(&flags.service, "service", "", "Kubernetes Service to connect")
	cmd.Flags().StringVarP(&flags.namespace, "namespace", "n", "default", "Namespace of the Service")
	cmd.Flags().BoolVarP(&flags.yes, "yes", "y", false, "Buy without asking")
	return cmd
}

func newLoadBalancerConnectCmd() *cobra.Command {
	var flags loadBalancerFlags
	cmd := &cobra.Command{
		Use:   "connect [cluster]",
		Short: "Connect a Service to a load balancer you already have",
		Example: `  brimble cluster lb connect my-cluster
  brimble cluster lb connect my-cluster --service web --namespace shop`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeClusterArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			clusterID, err := pickCluster(cmd.Context(), argOr(args, 0))
			if err != nil {
				return err
			}
			return connectLoadBalancer(cmd.Context(), clusterID, flags)
		},
	}
	cmd.Flags().StringVar(&flags.service, "service", "", "Kubernetes Service to connect")
	cmd.Flags().StringVarP(&flags.namespace, "namespace", "n", "default", "Namespace of the Service")
	return cmd
}

func newLoadBalancerDeleteCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "delete [cluster] [load balancer]",
		Aliases: []string{"rm"},
		Short:   "Delete a load balancer and stop paying for it",
		Example: `  brimble cluster lb delete my-cluster
  brimble cluster lb delete my-cluster 203.0.113.10`,
		Args:              cobra.MaximumNArgs(2),
		ValidArgsFunction: completeClusterArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			clusterID, err := pickCluster(ctx, argOr(args, 0))
			if err != nil {
				return err
			}
			loadBalancers, err := loadLoadBalancers(ctx, clusterID)
			if err != nil {
				return err
			}
			loadBalancer, err := pickLoadBalancer(loadBalancers, argOr(args, 1))
			if err != nil {
				return err
			}
			ok, err := confirmOrAbort(yes, deletePrompt(loadBalancer), true)
			if err != nil || !ok {
				return err
			}
			var deleted client.LoadBalancer
			err = ui.WithSpinner("Deleting the load balancer…", func() error {
				var err error
				deleted, err = coreClient.DeleteLoadBalancer(ctx, clusterID, loadBalancer.ID, cfg.TeamID)
				return err
			})
			if err != nil {
				return err
			}
			if jsonOutput() {
				return printResult(deleted)
			}
			ui.Success("The load balancer is being deleted")
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip confirmation")
	return cmd
}

func loadLoadBalancers(ctx context.Context, clusterID string) ([]listedLoadBalancer, error) {
	var loadBalancers []client.LoadBalancer
	var services []client.LoadBalancerService
	err := ui.WithSpinner("Loading load balancers…", func() error {
		var err error
		if loadBalancers, err = coreClient.ListLoadBalancers(ctx, clusterID, cfg.TeamID); err != nil || len(loadBalancers) == 0 {
			return err
		}
		services, err = coreClient.LoadBalancerServices(ctx, clusterID, cfg.TeamID)
		return err
	})
	if err != nil {
		return nil, err
	}
	listed := make([]listedLoadBalancer, 0, len(loadBalancers))
	for _, loadBalancer := range loadBalancers {
		entry := listedLoadBalancer{LoadBalancer: loadBalancer}
		for _, service := range services {
			if loadBalancer.Address != "" && service.Address == loadBalancer.Address {
				entry.Service = service.Namespace + "/" + service.Name
			}
		}
		listed = append(listed, entry)
	}
	return listed, nil
}

func addLoadBalancer(ctx context.Context, clusterID string, flags loadBalancerFlags) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var services clusterServices
	if flags.service != "" {
		loadBalancers, err := loadLoadBalancers(ctx, clusterID)
		if err != nil {
			return err
		}
		if free := slices.IndexFunc(loadBalancers, listedLoadBalancer.isFree); free >= 0 {
			return fmt.Errorf("this cluster already has a free load balancer (%s). Use it with `%s`", loadBalancers[free].Address, connectCommand(clusterID, flags))
		}
		if services, err = openClusterServices(ctx, clusterID); err != nil {
			return err
		}
		if err := checkService(ctx, services, clusterID, flags); err != nil {
			return err
		}
	}
	size, err := pickLoadBalancerSize(ctx, clusterID, flags.size)
	if err != nil {
		return err
	}
	var price client.ClusterPrice
	err = ui.WithSpinner("Checking the price…", func() error {
		var err error
		price, err = coreClient.ClusterMachinePrice(ctx, clusterID, size.ID, cfg.TeamID)
		return err
	})
	if err != nil {
		return err
	}
	prompt := fmt.Sprintf("Add a load balancer (%s) for %s a month? You pay the first month now.", size.Name, monthlyPrice(price.MonthlyPriceCents))
	ok, err := confirmOrAbort(flags.yes, prompt, true)
	if err != nil || !ok {
		return err
	}
	ordered, err := orderLoadBalancer(ctx, clusterID, client.LoadBalancerOrder{Size: size.ID, Payment: price})
	if err != nil {
		return err
	}
	if ordered, err = waitForPayment(ctx, clusterID, ordered); err != nil {
		return err
	}
	if flags.service != "" {
		if _, err := services.expose(ctx, flags.namespace, flags.service, false); err != nil {
			return fmt.Errorf("your load balancer is paid for, but we couldn't connect %s: %w\n  Try again with `%s`", flags.service, err, connectCommand(clusterID, flags))
		}
	}
	ready, err := waitUntilCreated(ctx, clusterID, ordered.ID)
	if err != nil {
		return err
	}
	result := listedLoadBalancer{LoadBalancer: ready}
	if flags.service != "" {
		connected, err := waitUntilConnected(ctx, clusterID, flags)
		if err != nil {
			return err
		}
		result.Service, result.Address = connected.Namespace+"/"+connected.Name, connected.Address
	}
	if jsonOutput() {
		return printResult(result)
	}
	if flags.service == "" {
		ui.Success("Your load balancer is ready at %s", result.Address)
		ui.Hint("Connect an app with `brimble cluster lb connect %s`", clusterID)
		return nil
	}
	printConnected(result.Service, result.Address)
	return nil
}

func connectLoadBalancer(ctx context.Context, clusterID string, flags loadBalancerFlags) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	loadBalancers, err := loadLoadBalancers(ctx, clusterID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(loadBalancers, func(l listedLoadBalancer) bool { return l.isFree() || l.State == client.LoadBalancerCreating }) {
		return errors.New("this cluster has no free load balancer — add one with `brimble cluster lb add`")
	}
	services, err := openClusterServices(ctx, clusterID)
	if err != nil {
		return err
	}
	if flags.service == "" {
		picked, err := pickService(ctx, services)
		if err != nil {
			return err
		}
		flags.namespace, flags.service = picked.Metadata.Namespace, picked.Metadata.Name
	}
	if err := checkService(ctx, services, clusterID, flags); err != nil {
		return err
	}
	if _, err := services.expose(ctx, flags.namespace, flags.service, false); err != nil {
		return err
	}
	connected, err := waitUntilConnected(ctx, clusterID, flags)
	if err != nil {
		return err
	}
	if jsonOutput() {
		return printResult(connected)
	}
	printConnected(connected.Namespace+"/"+connected.Name, connected.Address)
	return nil
}

func checkService(ctx context.Context, services clusterServices, clusterID string, flags loadBalancerFlags) error {
	return ui.WithSpinner("Checking the Service…", func() error {
		service, err := services.expose(ctx, flags.namespace, flags.service, true)
		if err != nil {
			return err
		}
		if err := service.checkLoadBalancerSupport(); err != nil {
			return err
		}
		exposed, err := coreClient.LoadBalancerServices(ctx, clusterID, cfg.TeamID)
		if err != nil {
			return err
		}
		if i := slices.IndexFunc(exposed, flags.matches); i >= 0 && exposed[i].Address != "" {
			return fmt.Errorf("%s already has a load balancer (%s)", service.label(), exposed[i].Address)
		}
		return nil
	})
}

func pickService(ctx context.Context, services clusterServices) (kubernetesService, error) {
	var found []kubernetesService
	err := ui.WithSpinner("Loading Services…", func() error {
		var err error
		found, err = services.list(ctx)
		return err
	})
	if err != nil {
		return kubernetesService{}, err
	}
	found = slices.DeleteFunc(found, func(s kubernetesService) bool {
		system := strings.HasPrefix(s.Metadata.Namespace, "kube-") || strings.HasPrefix(s.Metadata.Namespace, "brimble-") || s.label() == "default/kubernetes"
		return system || s.Spec.ClusterIP == "None" || s.Spec.Type == "ExternalName"
	})
	if len(found) == 0 {
		return kubernetesService{}, errors.New("this cluster has no Services to connect yet")
	}
	if !ui.IsInteractive() {
		return kubernetesService{}, errors.New("a Service is required — pass its name with --service")
	}
	options := make([]ui.Option, 0, len(found))
	for _, service := range found {
		options = append(options, ui.Option{Label: service.label(), Value: service.label()})
	}
	label, err := ui.Select("Which Service?", options)
	if err != nil {
		return kubernetesService{}, err
	}
	return found[slices.IndexFunc(found, func(s kubernetesService) bool { return s.label() == label })], nil
}

func pickLoadBalancerSize(ctx context.Context, clusterID, wanted string) (client.ClusterSize, error) {
	var groups []client.ClusterSizeGroup
	err := ui.WithSpinner("Loading sizes…", func() error {
		cluster, err := coreClient.ReadCluster(ctx, clusterID, cfg.TeamID)
		if err != nil {
			return err
		}
		groups, err = coreClient.ClusterSizes(ctx, cluster.Region, cfg.TeamID)
		return err
	})
	if err != nil {
		return client.ClusterSize{}, err
	}
	var sizes []client.ClusterSize
	var ids []string
	var options []ui.Option
	for _, group := range groups {
		if strings.EqualFold(wanted, group.ID) {
			wanted = group.Recommended
		}
		for _, size := range group.Sizes {
			sizes = append(sizes, size)
			ids = append(ids, size.ID)
			label := fmt.Sprintf("%-7s %-16s $%.2f a month", group.Label, size.Name, size.MonthlyPriceUSD)
			options = append(options, ui.Option{Label: label, Value: size.ID})
		}
	}
	if wanted == "" {
		if !ui.IsInteractive() {
			return client.ClusterSize{}, fmt.Errorf("a size is required — pass --size with one of: %s", strings.Join(ids, ", "))
		}
		if wanted, err = ui.Select("Which size?", options); err != nil {
			return client.ClusterSize{}, err
		}
	}
	i := slices.Index(ids, wanted)
	if i < 0 {
		return client.ClusterSize{}, fmt.Errorf("size %q isn't available for this cluster — choose one of: %s", wanted, strings.Join(ids, ", "))
	}
	return sizes[i], nil
}

func pickLoadBalancer(loadBalancers []listedLoadBalancer, wanted string) (listedLoadBalancer, error) {
	if len(loadBalancers) == 0 {
		return listedLoadBalancer{}, errors.New("this cluster has no load balancers")
	}
	if wanted == "" {
		if !ui.IsInteractive() {
			return listedLoadBalancer{}, errors.New("a load balancer is required — pass its address or ID (see `brimble cluster lb list`)")
		}
		options := make([]ui.Option, 0, len(loadBalancers))
		for _, loadBalancer := range loadBalancers {
			options = append(options, ui.Option{Label: loadBalancer.label(), Value: loadBalancer.ID})
		}
		var err error
		if wanted, err = ui.Select("Which load balancer?", options); err != nil {
			return listedLoadBalancer{}, err
		}
	}
	i := slices.IndexFunc(loadBalancers, func(l listedLoadBalancer) bool { return l.ID == wanted || l.Address == wanted })
	if i < 0 {
		return listedLoadBalancer{}, fmt.Errorf("no load balancer %q in this cluster — see `brimble cluster lb list`", wanted)
	}
	return loadBalancers[i], nil
}

func orderLoadBalancer(ctx context.Context, clusterID string, order client.LoadBalancerOrder) (client.LoadBalancer, error) {
	key, err := newIdempotencyKey()
	if err != nil {
		return client.LoadBalancer{}, err
	}
	var ordered client.LoadBalancer
	err = ui.WithSpinner("Ordering the load balancer…", func() error {
		for attempt := 1; ; attempt++ {
			var err error
			if ordered, err = coreClient.AddLoadBalancer(ctx, clusterID, order, key, cfg.TeamID); err == nil || !isTemporary(err) {
				return err
			}
			if attempt == 3 {
				return fmt.Errorf("we couldn't confirm your order, so check `brimble cluster lb list %s` before you try again: %w", clusterID, err)
			}
			if err := pause(ctx, loadBalancerPoll); err != nil {
				return err
			}
		}
	})
	return ordered, err
}

func waitForPayment(ctx context.Context, clusterID string, ordered client.LoadBalancer) (client.LoadBalancer, error) {
	isSettled := func(l client.LoadBalancer) bool { return l.State != client.LoadBalancerAwaitingPayment }
	paid, err := pollLoadBalancer(ctx, clusterID, ordered.ID, "Confirming your payment…", loadBalancerPaymentWait, func(l client.LoadBalancer) bool {
		return isSettled(l) || l.Payment.Status == client.PaymentActionRequired
	})
	if err == nil && !isSettled(paid) {
		ui.Warn("Your bank wants you to confirm this payment. Open https://app.brimble.io/clusters/%s/networking to do that.", clusterID)
		paid, err = pollLoadBalancer(ctx, clusterID, ordered.ID, "Waiting for you to confirm the payment…", loadBalancerPaymentWait, isSettled)
	}
	if err != nil {
		return paid, err
	}
	return paid, loadBalancerProblem(paid)
}

func waitUntilCreated(ctx context.Context, clusterID, loadBalancerID string) (client.LoadBalancer, error) {
	created, err := pollLoadBalancer(ctx, clusterID, loadBalancerID, "Creating your load balancer, this takes a few minutes…", loadBalancerCreateWait, func(l client.LoadBalancer) bool {
		return l.State != client.LoadBalancerCreating
	})
	if err != nil {
		return created, err
	}
	return created, loadBalancerProblem(created)
}

func pollLoadBalancer(
	ctx context.Context, clusterID, loadBalancerID, message string, wait time.Duration, done func(client.LoadBalancer) bool,
) (client.LoadBalancer, error) {
	return poll(ctx, clusterID, message, wait, func() (client.LoadBalancer, bool, error) {
		loadBalancer, err := coreClient.ReadLoadBalancer(ctx, clusterID, loadBalancerID, cfg.TeamID)
		return loadBalancer, done(loadBalancer), err
	})
}

func waitUntilConnected(ctx context.Context, clusterID string, flags loadBalancerFlags) (client.LoadBalancerService, error) {
	return poll(ctx, clusterID, "Connecting "+flags.service+"…", loadBalancerConnectWait, func() (client.LoadBalancerService, bool, error) {
		exposed, err := coreClient.LoadBalancerServices(ctx, clusterID, cfg.TeamID)
		i := slices.IndexFunc(exposed, flags.matches)
		if err != nil || i < 0 {
			return client.LoadBalancerService{}, false, err
		}
		service := exposed[i]
		if service.State == client.ServiceFailed && service.Reason != client.ServiceWithoutFreeIP {
			return service, false, errors.New(service.Message)
		}
		return service, service.State == client.ServiceReady, nil
	})
}

func poll[T any](ctx context.Context, clusterID, message string, wait time.Duration, read func() (T, bool, error)) (T, error) {
	var value T
	deadline := time.Now().Add(wait)
	err := ui.WithSpinner(message, func() error {
		for {
			var done bool
			var err error
			value, done, err = read()
			if err != nil && !isTemporary(err) {
				return err
			}
			if err == nil && done {
				return nil
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("%w. Nothing is lost: check it with `brimble cluster lb list %s`", errStillWorking, clusterID)
			}
			if err := pause(ctx, loadBalancerPoll); err != nil {
				return err
			}
		}
	})
	return value, err
}

func pause(ctx context.Context, wait time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return nil
	}
}

func isTemporary(err error) bool {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status >= http.StatusInternalServerError || apiErr.Status == http.StatusTooManyRequests
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

func loadBalancerProblem(loadBalancer client.LoadBalancer) error {
	if loadBalancer.State == client.LoadBalancerCreating || loadBalancer.State == client.LoadBalancerReady {
		return nil
	}
	for _, message := range []string{loadBalancer.Payment.Message, loadBalancer.Error} {
		if message != "" {
			return errors.New(message)
		}
	}
	return errors.New("this load balancer was deleted before it was ready")
}

func (l listedLoadBalancer) isFree() bool {
	return l.State == client.LoadBalancerReady && l.Service == ""
}

func (l listedLoadBalancer) label() string {
	parts := []string{l.Address, l.Size, l.Service, loadBalancerStatus(l.LoadBalancer)}
	return joinNonEmpty("  ", parts...)
}

func (f loadBalancerFlags) matches(service client.LoadBalancerService) bool {
	return service.Namespace == f.namespace && service.Name == f.service
}

func connectCommand(clusterID string, flags loadBalancerFlags) string {
	return fmt.Sprintf("brimble cluster lb connect %s --service %s --namespace %s", clusterID, flags.service, flags.namespace)
}

func printConnected(service, address string) {
	ui.Success("%s is public at %s", service, address)
	ui.Hint("Point your domain to it with an A record")
}

func deletePrompt(loadBalancer listedLoadBalancer) string {
	if loadBalancer.State != client.LoadBalancerReady {
		return "Delete this load balancer? It isn't ready yet, so anything you paid for it is refunded."
	}
	prompt := fmt.Sprintf("Delete the load balancer at %s? You can't get this IP back, and the rest of the month isn't refunded.", loadBalancer.Address)
	if loadBalancer.Service != "" {
		prompt += fmt.Sprintf(" %s will stop working on it.", loadBalancer.Service)
	}
	return prompt
}

func loadBalancerRows(loadBalancers []listedLoadBalancer) [][]string {
	rows := make([][]string, 0, len(loadBalancers))
	for _, l := range loadBalancers {
		rows = append(rows, []string{
			l.Address, loadBalancerStatus(l.LoadBalancer), l.Size, l.Service, monthlyPrice(l.Payment.MonthlyPriceCents) + " a month", formatAgo(l.CreatedAt), ui.Dim(l.ID),
		})
	}
	return rows
}

func loadBalancerStatus(loadBalancer client.LoadBalancer) string {
	switch loadBalancer.State {
	case client.LoadBalancerReady:
		return ui.Green("● Ready")
	case client.LoadBalancerCreating:
		return ui.Yellow("● Creating")
	case client.LoadBalancerDeleting:
		return ui.Yellow("● Deleting")
	case client.LoadBalancerAwaitingPayment:
		return ui.Yellow("● Waiting for payment")
	case client.LoadBalancerRejected:
		return ui.Red("● Not paid")
	}
	return ui.Dim("● " + loadBalancer.State)
}

func monthlyPrice(cents int) string {
	return fmt.Sprintf("$%d.%02d", cents/100, cents%100)
}
