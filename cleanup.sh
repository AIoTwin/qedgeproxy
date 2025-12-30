kubectl delete pods,services -n simulator -l experiment=true

kubectl -n simulator delete virtualservice --all