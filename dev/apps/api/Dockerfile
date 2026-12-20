FROM busybox:stable
COPY version /version
# Slow steps, so a deploy runs long enough to follow its log.
RUN for i in 1 2 3 4 5; do echo "build step $i/5"; sleep 1; done
CMD ["sh", "-c", "echo api $(cat /version) started; touch /tmp/ready; exec sleep infinity"]
