package proxy

import (
	"context"
	"fmt"
	"log"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

type K8sClient struct {
	config     *rest.Config
	clientset  *kubernetes.Clientset
	simulation bool
	namespace  string
}

func NewK8sClient(kubeConfigPath string, simulation bool, namespace string) (*K8sClient, error) {
	// connect to Kubernetes cluster
	config, err := clientcmd.BuildConfigFromFlags("", kubeConfigPath)
	if err != nil {
		log.Println(err.Error())
		return nil, err
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		log.Println(err.Error())
		return nil, err
	}

	return &K8sClient{
		config:     config,
		clientset:  clientset,
		simulation: simulation,
		namespace:  namespace,
	}, nil
}

func (k8sClient *K8sClient) GetNodes() ([]*Node, error) {
	nodes := []*Node{}

	if k8sClient.simulation {
		podList, err := k8sClient.clientset.CoreV1().Pods(k8sClient.namespace).List(context.TODO(), metav1.ListOptions{
			LabelSelector: "service=qedgeproxy",
		})
		if err != nil {
			log.Println("Failed to retrieve proxy pods")
			return nil, err
		}

		for _, pod := range podList.Items {
			node := &Node{
				Id:        pod.Labels["node"],
				IpAddress: pod.Status.PodIP,
				ProxyIp:   pod.Status.PodIP,
			}

			nodes = append(nodes, node)
		}
	} else {
		nodesCoreList, err := k8sClient.clientset.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{})
		if err != nil {
			log.Println("Failed to retrieve nodes on node status")
			return nil, err
		}

		for _, nodeCore := range nodesCoreList.Items {
			if !isNodeReady(nodeCore) {
				continue
			}

			nodeModel := &Node{
				Id:        nodeCore.Name,
				IpAddress: nodeCore.Status.Addresses[0].Address,
				ProxyIp:   nodeCore.Status.Addresses[0].Address,
			}

			nodes = append(nodes, nodeModel)
		}
	}

	return nodes, nil
}

func (k8sClient *K8sClient) GetService(serviceName string) (*Service, error) {
	k8sService, err := k8sClient.clientset.CoreV1().Services(k8sClient.namespace).Get(context.TODO(), serviceName, metav1.GetOptions{})
	if err != nil {
		log.Fatalf("Failed to get service: %v", err)
	}

	servicePods, err := k8sClient.clientset.CoreV1().Pods(k8sClient.namespace).List(context.TODO(), metav1.ListOptions{
		LabelSelector: fmt.Sprintf("service=%s", serviceName),
	})
	if err != nil {
		log.Fatalf("Failed to get pods: %v", err)
	}

	instances := []*ServiceInstance{}
	for _, pod := range servicePods.Items {
		fmt.Printf("Pod: %s | Namespace: %s | Node: %s\n", pod.Name, pod.Namespace, pod.Spec.NodeName)

		hostNodeId := ""
		if k8sClient.simulation {
			hostNodeId = pod.Labels["node"]
		} else {
			hostNodeId = pod.Spec.NodeName
		}

		instance := &ServiceInstance{
			Id:         pod.Name,
			IpAddress:  pod.Status.PodIP,
			Port:       int64(pod.Spec.Containers[0].Ports[0].ContainerPort),
			HostNodeId: hostNodeId,
		}

		instances = append(instances, instance)
	}

	maxLatency, _ := strconv.ParseInt(k8sService.Labels["max-latency"], 10, 64)

	return &Service{
		Name:       k8sService.Name,
		MaxLatency: maxLatency,
		Instances:  instances,
	}, err
}

// HELPER METHODS

func isNodeReady(nodeCore corev1.Node) bool {
	for _, condition := range nodeCore.Status.Conditions {
		if condition.Type == "Ready" {
			if condition.Status == "True" {
				return true
			} else {
				return false
			}
		}
	}

	return false
}
