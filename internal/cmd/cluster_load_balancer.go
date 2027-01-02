package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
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

	unknownService = "unknown"
)

var errStillWorking = errors.New("this is taking longer than usual. Check it with `brimble cluster lb list`")

type loadBalancerFlags struct {
	size      string
	service   string
	namespace string
	another   bool
	yes       bool
}

type listedLoadBalancer struct {
	client.LoadBalancer
	Service string `json:"service"`
}

type loadBalancerPurchase struct {
	LoadBalancer client.LoadBalancer         `json:"loadBalancer"`
	Service      *client.LoadBalancerService `json:"service,omitempty"`
}

type orderedLoadBalancer struct {
	clusterID string
	id        string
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

If the cluster already has a load balancer that no Service uses, nothing is
bought. Add --another to buy one more.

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
	cmd.Flags().BoolVar(&flags.another, "another", false, "Buy one even if the cluster has a load balancer that no Service uses")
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
			if loadBalancer.State == client.LoadBalancerDeleting {
				return errors.New("this load balancer is already being deleted")
			}
			ok, err := confirmOrAbort(yes, deletePrompt(loadBalancer), true)
			if err != nil || !ok {
				return err
			}
			var deleted client.LoadBalancer
			err = ui.WithSpinner("Deleting the load balancer…", func() error {
				current, err := coreClient.ReadLoadBalancer(ctx, clusterID, loadBalancer.ID, cfg.TeamID)
				if err != nil {
					return err
				}
				if current.State != loadBalancer.State {
					return errors.New("this load balancer changed before you confirmed, so it wasn't deleted. Run the command again to see if you still get a refund")
				}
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
	var servicesErr error
	err := ui.WithSpinner("Loading load balancers…", func() error {
		var err error
		if loadBalancers, err = coreClient.ListLoadBalancers(ctx, clusterID, cfg.TeamID); err != nil || len(loadBalancers) == 0 {
			return err
		}
		services, servicesErr = coreClient.LoadBalancerServices(ctx, clusterID, cfg.TeamID)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if servicesErr != nil {
		ui.Warn("We can't see which Services use your load balancers right now: %v", servicesErr)
	}
	listed := make([]listedLoadBalancer, 0, len(loadBalancers))
	for _, loadBalancer := range loadBalancers {
		entry := listedLoadBalancer{LoadBalancer: loadBalancer}
		if servicesErr != nil && loadBalancer.State == client.LoadBalancerReady {
			entry.Service = unknownService
		}
		for _, service := range services {
			if loadBalancer.Address != "" && service.Address == loadBalancer.Address {
				entry.Service = service.Namespace + "/" + service.Name
			}
		}
		listed = append(listed, entry)
	}
	return listed, nil
}

func checkNoneUnused(ctx context.Context, clusterID string, flags loadBalancerFlags) error {
	loadBalancers, err := loadLoadBalancers(ctx, clusterID)
	if err != nil {
		return err
	}
	for _, loadBalancer := range loadBalancers {
		if loadBalancer.Service == unknownService {
			return errors.New("we can't check if you already have a free load balancer, so nothing was bought. Try again in a few minutes, or add --another to buy one anyway")
		}
		if loadBalancer.isUnused() {
			return fmt.Errorf("this cluster already has a load balancer that no Service uses (%s), so nothing was bought.\n  Use it with `%s`, or add --another to buy one more", loadBalancer.label(), connectCommand(clusterID, flags))
		}
	}
	return nil
}

func addLoadBalancer(ctx context.Context, clusterID string, flags loadBalancerFlags) error {
	if !flags.another {
		if err := checkNoneUnused(ctx, clusterID, flags); err != nil {
			return err
		}
	}
	var service kubernetesService
	if flags.service != "" {
		var err error
		if service, err = checkServiceBeforePaying(ctx, clusterID, flags); err != nil {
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
	if !flags.another {
		if err := checkNoneUnused(ctx, clusterID, flags); err != nil {
			return err
		}
	}
	ordered, err := orderLoadBalancer(ctx, clusterID, client.LoadBalancerOrder{Size: size.ID, Payment: price})
	if err != nil {
		return err
	}
	ui.Info("Ordered load balancer %s. If this command stops, don't order again: continue with `%s`", ordered.id, connectCommand(clusterID, flags))
	if err := ordered.waitForPayment(ctx); err != nil {
		return err
	}
	if flags.service != "" {
		if err := exposeAfterPayment(ctx, clusterID, service.Metadata); err != nil {
			return fmt.Errorf("your load balancer is paid for, but %s isn't connected: %w", service.label(), err)
		}
	}
	ready, err := ordered.waitUntilCreated(ctx)
	if err != nil {
		return err
	}
	purchase := loadBalancerPurchase{LoadBalancer: ready}
	if flags.service != "" {
		connected, err := waitUntilConnected(ctx, clusterID, service, loadBalancerConnectWait)
		if err != nil {
			return err
		}
		purchase.Service = &connected
	}
	if jsonOutput() {
		return printResult(purchase)
	}
	printPurchase(clusterID, purchase)
	return nil
}

func connectLoadBalancer(ctx context.Context, clusterID string, flags loadBalancerFlags) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	loadBalancers, err := loadLoadBalancers(ctx, clusterID)
	if err != nil {
		return err
	}
	usable := slices.DeleteFunc(loadBalancers, func(l listedLoadBalancer) bool { return !l.isUnused() && l.Service != unknownService })
	if len(usable) == 0 {
		return errors.New("this cluster has no free load balancer — add one with `brimble cluster lb add`")
	}
	if slices.ContainsFunc(usable, func(l listedLoadBalancer) bool { return l.Payment.Status == client.PaymentActionRequired }) {
		warnBankStep(clusterID)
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
	service, err := checkService(ctx, services, clusterID, flags)
	if err != nil {
		return err
	}
	if _, err := services.expose(ctx, service.Metadata, false); err != nil {
		return err
	}
	connected, err := waitUntilConnected(ctx, clusterID, service, loadBalancerCreateWait)
	if err != nil {
		return err
	}
	if jsonOutput() {
		return printResult(connected)
	}
	printConnected(connected)
	return nil
}

func checkServiceBeforePaying(ctx context.Context, clusterID string, flags loadBalancerFlags) (kubernetesService, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	services, err := openClusterServices(ctx, clusterID)
	if err != nil {
		return kubernetesService{}, err
	}
	return checkService(ctx, services, clusterID, flags)
}

func exposeAfterPayment(ctx context.Context, clusterID string, service serviceMetadata) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	services, err := openClusterServices(ctx, clusterID)
	if err != nil {
		return err
	}
	_, err = services.expose(ctx, service, false)
	return err
}

func checkService(ctx context.Context, services clusterServices, clusterID string, flags loadBalancerFlags) (kubernetesService, error) {
	var service kubernetesService
	err := ui.WithSpinner("Checking the Service…", func() error {
		var err error
		if service, err = services.expose(ctx, serviceMetadata{Namespace: flags.namespace, Name: flags.service}, true); err != nil {
			return err
		}
		if err := service.checkLoadBalancerSupport(); err != nil {
			return err
		}
		exposed, err := coreClient.LoadBalancerServices(ctx, clusterID, cfg.TeamID)
		if err != nil {
			return err
		}
		if i := slices.IndexFunc(exposed, service.isReportedAs); i >= 0 && exposed[i].Address != "" {
			return fmt.Errorf("%s already has a load balancer (%s)", service.label(), exposed[i].Address)
		}
		return nil
	})
	return service, err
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

func orderLoadBalancer(ctx context.Context, clusterID string, order client.LoadBalancerOrder) (orderedLoadBalancer, error) {
	key := newIdempotencyKey()
	var ordered client.LoadBalancer
	err := ui.WithSpinner("Ordering the load balancer…", func() error {
		for attempt := 1; ; attempt++ {
			var err error
			if ordered, err = coreClient.AddLoadBalancer(ctx, clusterID, order, key, cfg.TeamID); err == nil || !isTemporary(err) {
				return err
			}
			if attempt == 3 {
				ui.Warn("We couldn't confirm your order. Check `brimble cluster lb list %s` before you try again", clusterID)
				return err
			}
			if err := pause(ctx, loadBalancerPoll); err != nil {
				return err
			}
		}
	})
	return orderedLoadBalancer{clusterID: clusterID, id: ordered.ID}, err
}

func (o orderedLoadBalancer) waitForPayment(ctx context.Context) error {
	isSettled := func(l client.LoadBalancer) bool { return l.State != client.LoadBalancerAwaitingPayment }
	paid, err := o.waitUntil(ctx, "Confirming your payment…", loadBalancerPaymentWait, func(l client.LoadBalancer) bool {
		return isSettled(l) || l.Payment.Status == client.PaymentActionRequired
	})
	if err == nil && !isSettled(paid) {
		warnBankStep(o.clusterID)
		paid, err = o.waitUntil(ctx, "Waiting for you to confirm the payment…", loadBalancerPaymentWait, isSettled)
	}
	if err != nil {
		return err
	}
	return loadBalancerProblem(paid)
}

func (o orderedLoadBalancer) waitUntilCreated(ctx context.Context) (client.LoadBalancer, error) {
	created, err := o.waitUntil(ctx, "Creating your load balancer, this takes a few minutes…", loadBalancerCreateWait, func(l client.LoadBalancer) bool {
		isWithoutAddress := l.State == client.LoadBalancerReady && l.Address == ""
		return l.State != client.LoadBalancerCreating && !isWithoutAddress
	})
	if err != nil {
		return created, err
	}
	return created, loadBalancerProblem(created)
}

func (o orderedLoadBalancer) waitUntil(ctx context.Context, message string, limit time.Duration, isDone func(client.LoadBalancer) bool) (client.LoadBalancer, error) {
	return poll(ctx, message, limit, func(ctx context.Context) (client.LoadBalancer, bool, error) {
		loadBalancer, err := coreClient.ReadLoadBalancer(ctx, o.clusterID, o.id, cfg.TeamID)
		return loadBalancer, isDone(loadBalancer), err
	})
}

func waitUntilConnected(ctx context.Context, clusterID string, service kubernetesService, limit time.Duration) (client.LoadBalancerService, error) {
	connected, err := poll(ctx, "Connecting "+service.label()+"…", limit, func(ctx context.Context) (client.LoadBalancerService, bool, error) {
		exposed, err := coreClient.LoadBalancerServices(ctx, clusterID, cfg.TeamID)
		i := slices.IndexFunc(exposed, service.isReportedAs)
		if err != nil || i < 0 {
			return client.LoadBalancerService{}, false, err
		}
		reported := exposed[i]
		if reported.State == client.ServiceFailed && reported.Reason != client.ServiceWithoutFreeIP {
			return reported, false, errors.New(reported.Message)
		}
		return reported, reported.State == client.ServiceReady && reported.Address != "", nil
	})
	if errors.Is(err, errStillWorking) && connected.Message != "" {
		return connected, fmt.Errorf("%s isn't connected yet: %s", service.label(), connected.Message)
	}
	return connected, err
}

func poll[T any](ctx context.Context, message string, limit time.Duration, read func(context.Context) (T, bool, error)) (T, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, limit, errStillWorking)
	defer cancel()
	var latest T
	err := ui.WithSpinner(message, func() error {
		for {
			value, done, err := read(ctx)
			if err != nil && ctx.Err() == nil && !isTemporary(err) {
				return err
			}
			if err == nil {
				latest = value
				if done {
					return nil
				}
			}
			if err := pause(ctx, loadBalancerPoll); err != nil {
				return err
			}
		}
	})
	return latest, err
}

func pause(ctx context.Context, wait time.Duration) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-time.After(wait):
		return nil
	}
}

func isTemporary(err error) bool {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status >= http.StatusInternalServerError || apiErr.Status == http.StatusTooManyRequests
	}
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF)
}

func loadBalancerProblem(loadBalancer client.LoadBalancer) error {
	switch loadBalancer.State {
	case client.LoadBalancerCreating, client.LoadBalancerReady:
		return nil
	case client.LoadBalancerRejected:
		if loadBalancer.Payment.Message != "" {
			return errors.New(loadBalancer.Payment.Message)
		}
		return errors.New("your payment didn't go through, so the load balancer wasn't created")
	case client.LoadBalancerDeleting, client.LoadBalancerDeleted:
		return errors.New("this load balancer was deleted before it was ready")
	}
	return fmt.Errorf("load balancer %s has a status this version of the CLI doesn't know (%s). Update with `brimble upgrade`, then check `brimble cluster lb list`", loadBalancer.ID, loadBalancer.State)
}

func (l listedLoadBalancer) isUnused() bool {
	return l.Service == "" && l.State != client.LoadBalancerDeleting
}

func (l listedLoadBalancer) label() string {
	return joinNonEmpty("  ", l.Address, l.Size, l.Service, loadBalancerStatus(l.LoadBalancer), l.ID)
}

func (s kubernetesService) isReportedAs(reported client.LoadBalancerService) bool {
	return reported.ServiceUID == s.Metadata.UID
}

func connectCommand(clusterID string, flags loadBalancerFlags) string {
	command := "brimble cluster lb connect " + clusterID
	if flags.service != "" {
		command += " --service " + flags.service + " --namespace " + flags.namespace
	}
	return command
}

func warnBankStep(clusterID string) {
	ui.Warn("Your bank wants you to confirm this payment. Open https://app.brimble.io/clusters/%s/networking to do that.", clusterID)
}

func printPurchase(clusterID string, purchase loadBalancerPurchase) {
	if purchase.Service == nil {
		ui.Success("Your load balancer is ready at %s", purchase.LoadBalancer.Address)
		ui.Hint("Connect an app with `brimble cluster lb connect %s`", clusterID)
		return
	}
	printConnected(*purchase.Service)
	if purchase.Service.Address != purchase.LoadBalancer.Address {
		ui.Info("It took another free load balancer. The one you bought is at %s", purchase.LoadBalancer.Address)
	}
}

func printConnected(service client.LoadBalancerService) {
	ui.Success("%s/%s is public at %s", service.Namespace, service.Name, service.Address)
	ui.Hint("Point your domain to it with an A record")
}

func deletePrompt(loadBalancer listedLoadBalancer) string {
	switch loadBalancer.State {
	case client.LoadBalancerAwaitingPayment:
		return "Cancel this load balancer? If your payment already went through, it is refunded."
	case client.LoadBalancerCreating:
		return "Delete this load balancer? It isn't ready yet, so what you paid for it is refunded."
	}
	prompt := fmt.Sprintf("Delete the load balancer at %s? You can't get this IP back, and the rest of the month isn't refunded.", loadBalancer.Address)
	switch loadBalancer.Service {
	case "":
	case unknownService:
		prompt += " We can't see if an app uses it right now."
	default:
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
