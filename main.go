package main

import (
	"log"
	"os"
	"qedgeproxy-k8s/proxy"
	"strconv"
	"time"
)

func main() {
	simulation, _ := strconv.ParseBool(os.Getenv("QEDGEPROXY_SIMULATION"))
	nodeId := os.Getenv("QEDGEPROXY_NODE_ID")
	namespace := os.Getenv("QEDGEPROXY_NAMESPACE")
	proxyServerPort, _ := strconv.ParseInt(os.Getenv("QEDGEPROXY_PORT"), 10, 64)

	kubeConfigPath := os.Getenv("QEDGEPROXY_KUBECONFIG_PATH")
	k8sClient, err := proxy.NewK8sClient(kubeConfigPath, simulation, namespace)
	if err != nil {
		log.Fatal("Error while initializing k8s client ::", err.Error())
		return
	}

	mqttBrokerUrl := os.Getenv("QEDGEPROXY_MQTT_BROKER_URL")
	pmc := createMqttClient(mqttBrokerUrl, nodeId)

	proxyType := os.Getenv("QEDGEPROXY_TYPE")
	infrastructure := &proxy.Infrastructure{
		Nodes:         []*proxy.Node{},
		NodeLatencies: make(map[string]int64),
		Services:      make(map[string]*proxy.Service),
	}

	var proxyImplementation proxy.ProxyInterface
	switch proxyType {
	case "qedgeproxy":
		proxyImplementation = proxy.NewQEdgeProxy(infrastructure)
	case "dec-sarsa":
		proxyImplementation = proxy.NewDecSARSA(infrastructure)
	case "proximity":
		proxyImplementation = proxy.NewProximity(infrastructure)
	default:
		log.Fatal("Invalid proxy type")
		return
	}

	qEdgeProxy := proxy.NewProxy(k8sClient, pmc, infrastructure, proxyServerPort, nodeId, simulation, proxyImplementation)
	qEdgeProxy.StartHttpServer()
}

func createMqttClient(brokerUrl string, clientId string) *proxy.PahoMqttClient {
	for try := 1; try <= 6; try++ {
		pmc, err := proxy.NewPahoMqttClient(brokerUrl, clientId)
		if err != nil {
			time.Sleep(10 * time.Second)
		} else {
			return pmc
		}
	}

	return nil
}
