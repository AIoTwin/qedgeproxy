package proxy

import "fmt"

type Infrastructure struct {
	NodeLatencies map[string]int64
	Nodes         []*Node
	Services      map[string]*Service
}

func (infrastructure *Infrastructure) printInfrastructure() string {
	result := "Printing infrastructure:\n"

	result += infrastructure.printNodes()
	result += infrastructure.printLatencies()
	result += infrastructure.printServices()

	return result
}

func (infrastructure *Infrastructure) printNodes() string {
	result := "Nodes:\n"
	for _, node := range infrastructure.Nodes {
		result += fmt.Sprintf("\t%s\n", node.Id)
	}

	return result
}

func (infrastructure *Infrastructure) printLatencies() string {
	result := "Latencies:\n"
	for node, latency := range infrastructure.NodeLatencies {
		result += fmt.Sprintf("\t%s -> %d ms\n", node, latency)
	}

	return result
}

func (infrastructure *Infrastructure) printServices() string {
	result := "Services:\n"
	for _, service := range infrastructure.Services {
		result += fmt.Sprintf("\t%s -> %d (max latency)\n", service.Name, service.MaxLatency)
		for _, instance := range service.Instances {
			result += fmt.Sprintf("\t\t%s -> %s:%d (url) | %s (node)\n", instance.Id, instance.IpAddress, instance.Port, instance.HostNodeId)
		}
	}

	return result
}

type Node struct {
	Id        string
	IpAddress string
	ProxyIp   string
}

type Service struct {
	Name       string
	MaxLatency int64
	Instances  []*ServiceInstance
}

type ServiceInstance struct {
	Id         string
	IpAddress  string
	Port       int64
	HostNodeId string
}
